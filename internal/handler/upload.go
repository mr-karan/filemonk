package handler

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

// ErrInvalidFilename is returned when a filename contains path traversal attempts
var ErrInvalidFilename = errors.New("invalid filename: contains path traversal characters")

// sanitizeFilename removes path separators and traversal attempts from a filename.
// Returns an error if the filename is empty or contains only invalid characters.
func sanitizeFilename(filename string) (string, error) {
	// Get only the base name (remove any directory components)
	filename = filepath.Base(filename)

	// Reject if it's a traversal attempt or empty
	if filename == "." || filename == ".." || filename == "" {
		return "", ErrInvalidFilename
	}

	// Additional check: ensure no path separators remain
	if strings.ContainsAny(filename, `/\`) {
		return "", ErrInvalidFilename
	}

	// Reject filenames starting with a dot followed by dot (hidden traversal)
	if strings.HasPrefix(filename, "..") {
		return "", ErrInvalidFilename
	}

	return filename, nil
}

func buildStorageKey(projectID uuid.UUID, folderPath, fileID, filename string) string {
	relativePath := strings.TrimPrefix(folderPath, "/")
	return path.Join(projectID.String(), relativePath, fileID, filename)
}

// UploadHandler handles TUS upload endpoints
type UploadHandler struct {
	fileRepo       *repository.FileRepository
	folderRepo     *repository.FolderRepository
	projectRepo    *repository.ProjectRepository
	uploadRepo     *repository.IncompleteUploadRepository
	storageManager *storage.Manager
	auditService   *service.AuditService
	// settings supplies the upload limits, read per request so an admin's
	// change takes effect without a restart.
	settings   *service.SettingsService
	authorizer *authorization.Evaluator
	// limits resolves the ceiling for a specific project, which may be lower
	// than the instance setting because its team says so.
	limits    *service.LimitsService
	uploadTTL time.Duration
	logger    *slog.Logger

	cleanupRunning  atomic.Bool
	lastCleanupTime atomic.Int64
	metrics         uploadMetrics
	// publications holds the assemblies this process is running, by upload
	// ID, so a request arriving mid-publication joins it instead of racing it.
	publications sync.Map
	background   sync.WaitGroup
	publishWait  time.Duration
}

// uploadMetrics tracks sessions created by this process and terminal results it
// has already counted. PostgreSQL stores upload state. These maps stop retries
// from double-counting completion or cancellation. They also prevent cleanup
// after a restart from decrementing a gauge that another process incremented.
type uploadMetrics struct {
	active   sync.Map
	terminal sync.Map
}

func (m *uploadMetrics) created(id uuid.UUID) {
	m.active.Store(id, struct{}{})
	metrics.UploadOperations.WithLabelValues("tus", "created").Inc()
	metrics.ActiveUploads.Inc()
}

func (m *uploadMetrics) completed(id uuid.UUID, size int64) {
	if _, loaded := m.terminal.LoadOrStore(id, struct{}{}); loaded {
		return
	}
	if _, loaded := m.active.LoadAndDelete(id); loaded {
		metrics.ActiveUploads.Dec()
	}
	metrics.UploadOperations.WithLabelValues("tus", "completed").Inc()
	metrics.UploadBytesTotal.AddInt64(size)
}

func (m *uploadMetrics) discarded(id uuid.UUID) {
	if _, loaded := m.terminal.LoadOrStore(id, struct{}{}); loaded {
		return
	}
	if _, loaded := m.active.LoadAndDelete(id); loaded {
		metrics.ActiveUploads.Dec()
	}
	metrics.UploadOperations.WithLabelValues("tus", "canceled").Inc()
}

func (m *uploadMetrics) forget(id uuid.UUID) {
	m.terminal.Delete(id)
}

// NewUploadHandler creates a new UploadHandler
func NewUploadHandler(
	fileRepo *repository.FileRepository,
	folderRepo *repository.FolderRepository,
	projectRepo *repository.ProjectRepository,
	uploadRepo *repository.IncompleteUploadRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	settings *service.SettingsService,
	authorizer *authorization.Evaluator,
	limits *service.LimitsService,
	uploadTTL time.Duration,
	logger *slog.Logger,
) *UploadHandler {
	return &UploadHandler{
		fileRepo:       fileRepo,
		folderRepo:     folderRepo,
		projectRepo:    projectRepo,
		uploadRepo:     uploadRepo,
		storageManager: storageManager,
		auditService:   auditService,
		settings:       settings,
		authorizer:     authorizer,
		limits:         limits,
		uploadTTL:      uploadTTL,
		logger:         logger.With("component", "upload_handler"),
		publishWait:    defaultPublishWait,
	}
}

// RegisterRoutes registers upload routes
func (h *UploadHandler) RegisterRoutes(r chi.Router) {
	r.Use(h.tusProtocol)
	r.Options("/", h.Options)
	r.Options("/{id}", h.Options)
	r.Post("/", h.Create)
	r.Head("/{id}", h.GetOffset)
	r.Patch("/{id}", h.Upload)
	r.Delete("/{id}", h.Cancel)
}

// Wait blocks until every background publication has finished. Shutdown
// calls it after the listener closes so an assembly is not cut off mid-way;
// one that is anyway resumes from its durable blocks on the next HEAD.
func (h *UploadHandler) Wait() {
	h.background.Wait()
}

// TUS Protocol version
const tusVersion = "1.0.0"

// uploadLeaseTTL bounds how long one chunk may hold a session before another
// request may take it over. Long enough for a slow client to finish a chunk on
// a bad connection, short enough that a server killed mid-write does not
// strand the upload for a noticeable time.
const uploadLeaseTTL = 5 * time.Minute

const cleanupIntervalNanos = int64(5 * time.Minute)

const expiredUploadCleanupBatch = 20

func (h *UploadHandler) maybeCleanupExpiredUploads(ctx context.Context) {
	now := time.Now().UnixNano()
	lastCleanup := h.lastCleanupTime.Load()
	if now-lastCleanup < cleanupIntervalNanos {
		return
	}

	if !h.cleanupRunning.CompareAndSwap(false, true) {
		return
	}

	h.lastCleanupTime.Store(now)
	go func() {
		defer h.cleanupRunning.Store(false)
		h.cleanupExpiredUploads(context.Background())
	}()
}

func (h *UploadHandler) cleanupExpiredUploads(ctx context.Context) {
	if err := h.uploadRepo.CleanupReceipts(ctx); err != nil {
		h.logger.Error("failed to clean upload receipts", "error", err)
	}
	if h.uploadTTL <= 0 {
		return
	}
	expired, err := h.uploadRepo.DeleteExpired(ctx, time.Now().Add(-h.uploadTTL), expiredUploadCleanupBatch)
	if err != nil {
		h.logger.Error("failed to remove expired uploads", "error", err)
		return
	}
	for _, id := range expired {
		h.metrics.discarded(id)
		h.metrics.forget(id)
	}
}

// discardUpload throws away an upload session. Its staged blocks cascade in
// the database and their objects are queued for deletion by trigger, so
// there is nothing else to clean.
func (h *UploadHandler) discardUpload(ctx context.Context, upload *model.IncompleteUpload) {
	if err := h.uploadRepo.Delete(ctx, upload.ID); err != nil {
		h.metrics.discarded(upload.ID)
		return
	}
	h.metrics.discarded(upload.ID)
	h.metrics.forget(upload.ID)
}

// CleanupExpired removes expired uploads.
func (h *UploadHandler) CleanupExpired(ctx context.Context) {
	h.cleanupExpiredUploads(ctx)
}

// maxFileSizeFor is the largest single upload allowed in one project, which a
// team may have set lower than the instance default. 0 means no limit, which
// callers must treat as "skip the check".
func (h *UploadHandler) maxFileSizeFor(ctx context.Context, projectID uuid.UUID) int64 {
	return h.limits.ForProject(ctx, projectID).MaxFileSizeBytes
}

// maxFileSize is the instance-wide ceiling, for the paths that have no project
// in hand.
func (h *UploadHandler) maxFileSize() int64 {
	return h.settings.Get().MaxFileSizeBytes
}

func (h *UploadHandler) checksumHasher(state []byte) (hash.Hash, error) {
	hasher := sha256.New()
	if len(state) == 0 {
		return hasher, nil
	}
	unmarshaler, ok := hasher.(encoding.BinaryUnmarshaler)
	if !ok {
		return nil, fmt.Errorf("hash state not supported")
	}
	if err := unmarshaler.UnmarshalBinary(state); err != nil {
		return nil, fmt.Errorf("failed to restore hash state: %w", err)
	}
	return hasher, nil
}

func (h *UploadHandler) marshalChecksumState(hasher hash.Hash) ([]byte, error) {
	marshaler, ok := hasher.(encoding.BinaryMarshaler)
	if !ok {
		return nil, fmt.Errorf("hash state not supported")
	}
	return marshaler.MarshalBinary()
}

// Create creates a new upload
func (h *UploadHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	h.maybeCleanupExpiredUploads(r.Context())

	// Parse upload length
	uploadLength, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
	if err != nil || uploadLength < 0 {
		http.Error(w, "invalid Upload-Length", http.StatusBadRequest)
		return
	}

	if maxSize := h.maxFileSizeFor(r.Context(), project.ID); maxSize > 0 && uploadLength > maxSize {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}

	// Parse upload metadata
	metadata, err := parseUploadMetadata(r.Header.Get("Upload-Metadata"))
	if err != nil {
		http.Error(w, "invalid Upload-Metadata", http.StatusBadRequest)
		return
	}
	policyChoice := model.UploadConflictPolicy(metadata["conflict_policy"])
	if policyChoice == "" {
		policyChoice = model.UploadConflictError
	}
	if policyChoice != model.UploadConflictError && policyChoice != model.UploadConflictSkip && policyChoice != model.UploadConflictKeepBoth && policyChoice != model.UploadConflictReplace {
		BadRequest(w, "invalid conflict_policy")
		return
	}

	filename := metadata["filename"]
	if filename == "" {
		http.Error(w, "filename required in Upload-Metadata", http.StatusBadRequest)
		return
	}

	filename, err = sanitizeFilename(filename)
	if err != nil {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}
	policy := h.settings.UploadPolicy()
	if !policy.Allows(filename) {
		FileTypeNotAllowed(w, filename, policy)
		return
	}

	folderIDStr := metadata["folder_id"]
	var folderID uuid.UUID
	if folderIDStr != "" {
		folderID, err = uuid.Parse(folderIDStr)
		if err != nil {
			http.Error(w, "invalid folder_id in Upload-Metadata", http.StatusBadRequest)
			return
		}
	} else {
		// Use root folder
		root, err := h.folderRepo.GetRootFolder(r.Context(), project.ID, user.ID)
		if err != nil {
			http.Error(w, "failed to get root folder", http.StatusInternalServerError)
			return
		}
		folderID = root.ID
	}

	// Verify folder belongs to project
	folder, err := h.folderRepo.GetByID(r.Context(), folderID)
	if err != nil || folder == nil || folder.ProjectID != project.ID {
		http.Error(w, "invalid folder", http.StatusBadRequest)
		return
	}

	// Generate storage key
	uploadID := uuid.New()
	storageKey := buildStorageKey(project.ID, folder.Path, uploadID.String(), filename)
	// `filetype` is the conventional TUS key used by most clients; accept it
	// as a fallback so uploads don't all land as application/octet-stream.
	mimeType := metadata["content_type"]
	if mimeType == "" {
		mimeType = metadata["filetype"]
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	var ttlDays *int
	clearTTL := metadata["clear_ttl"] == "true"
	if clearTTL {
		zero := 0
		ttlDays = &zero
	} else if ttlStr := metadata["ttl_days"]; ttlStr != "" {
		ttl, err := strconv.Atoi(ttlStr)
		if err != nil {
			http.Error(w, "invalid ttl_days: must be a number", http.StatusBadRequest)
			return
		}
		if ttl <= 0 {
			http.Error(w, "invalid ttl_days: must be greater than 0", http.StatusBadRequest)
			return
		}
		ttlDays = &ttl
	}

	backend := h.storageManager.GetBackendForProject(project)

	upload := &model.IncompleteUpload{
		ConflictPolicy: policyChoice,
		ID:             uploadID,
		ProjectID:      project.ID,
		FolderID:       folderID,
		Filename:       filename,
		SizeBytes:      uploadLength,
		OffsetBytes:    0,
		MimeType:       mimeType,
		StorageKey:     storageKey,
		TTLDays:        ttlDays,
		UploadedBy:     user.ID,
	}
	if policyChoice == model.UploadConflictReplace {
		target, targetErr := uuid.Parse(metadata["replace_file_id"])
		expected, expectedErr := uuid.Parse(metadata["expected_revision_id"])
		if targetErr != nil || expectedErr != nil {
			BadRequest(w, "replace requires replace_file_id and expected_revision_id UUIDs")
			return
		}
		file, err := h.fileRepo.GetByIDForProject(r.Context(), target, project.ID)
		if err != nil {
			InternalError(w, "failed to get replacement target")
			return
		}
		if file == nil || file.FolderID != folderID || file.Name != filename || file.RevisionID != expected {
			h.respondUploadPublicationError(w, repository.ErrRevisionConflict)
			return
		}
		upload.ReplaceFileID, upload.ExpectedRevisionID = &target, &expected
		if err := h.authorizeReplacement(r.Context(), project, upload); err != nil {
			Forbidden(w, "replacement requires upload and delete permissions")
			return
		}
	}
	plannedName := filename
	if policyChoice != model.UploadConflictError && policyChoice != model.UploadConflictReplace {
		plannedName, err = h.projectRepo.PlanUploadName(r.Context(), folderID, filename, policyChoice)
		if err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
	}
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(plannedName)))
	if err := h.checkUploadQuota(r.Context(), project, upload); err != nil {
		h.respondUploadPublicationError(w, err)
		return
	}

	if err := h.uploadRepo.Create(r.Context(), upload); err != nil {
		http.Error(w, "failed to create upload", http.StatusInternalServerError)
		return
	}

	h.metrics.created(uploadID)
	w.Header().Set("Location", fmt.Sprintf("/api/v1/projects/%s/upload/%s", project.Slug, uploadID))
	if uploadLength == 0 {
		lease, err := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
		if err != nil {
			InternalError(w, "failed to lock empty upload")
			return
		}
		file, err := h.awaitPublication(r, project, upload, lease, backend)
		if err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
		setPublishedHeaders(w, file)
		w.Header().Set("Upload-Offset", "0")
	}
	h.setUploadExpiry(w, upload)
	w.WriteHeader(http.StatusCreated)
}

// checkUploadQuota is the advisory pre-check for new files. Publication
// checks the effective quota under lock, after pruning any replaced versions.
func (h *UploadHandler) checkUploadQuota(ctx context.Context, project *model.Project, upload *model.IncompleteUpload) error {
	if upload.ReplaceFileID != nil || project.StorageQuotaBytes == nil {
		return nil
	}
	used, err := h.projectRepo.GetStorageUsed(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("checking storage quota: %w", err)
	}
	if used+upload.SizeBytes > *project.StorageQuotaBytes {
		return repository.ErrQuotaExceeded
	}
	return nil
}

// GetOffset returns the current offset. A complete upload that has not yet
// published is published here, so a client that lost the final PATCH
// response only ever has to ask again.
func (h *UploadHandler) GetOffset(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}

	uploadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "invalid upload ID", http.StatusBadRequest)
		return
	}

	upload, err := h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil {
		http.Error(w, "failed to get upload", http.StatusInternalServerError)
		return
	}
	// Scope to the project in the URL. Unlike PATCH and DELETE this was
	// unchecked, so knowing a UUID revealed another project's upload offset
	// and size — and an expired one was deleted using the wrong project's
	// storage backend.
	if upload == nil && h.serveUploadReceipt(w, r, uploadID, project.ID, user.ID) {
		return
	}
	if upload == nil || upload.ProjectID != project.ID || upload.UploadedBy != user.ID {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if h.uploadTTL > 0 && time.Since(upload.UpdatedAt) > h.uploadTTL {
		lease, leaseErr := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
		if leaseErr != nil {
			if errors.Is(leaseErr, repository.ErrUploadBusy) {
				http.Error(w, "another request is writing to this upload", http.StatusConflict)
				return
			}
			http.Error(w, "upload not found", http.StatusNotFound)
			return
		}
		defer func() { _ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease) }()

		upload, err = h.uploadRepo.GetByID(r.Context(), uploadID)
		if err != nil || upload == nil {
			http.Error(w, "upload not found", http.StatusNotFound)
			return
		}
		if time.Since(upload.UpdatedAt) > h.uploadTTL {
			h.discardUpload(r.Context(), upload)
			http.Error(w, "upload expired", http.StatusNotFound)
			return
		}
	}

	if upload.OffsetBytes == upload.SizeBytes {
		file, err := h.joinPublication(r, project, upload)
		if err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
		setPublishedHeaders(w, file)
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(upload.OffsetBytes, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(upload.SizeBytes, 10))
	h.setUploadExpiry(w, upload)
	w.WriteHeader(http.StatusOK)
}

// Upload handles chunk uploads
func (h *UploadHandler) Upload(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	uploadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "invalid upload ID", http.StatusBadRequest)
		return
	}

	upload, err := h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil {
		http.Error(w, "failed to get upload", http.StatusInternalServerError)
		return
	}
	if upload == nil && h.serveUploadReceipt(w, r, uploadID, project.ID, user.ID) {
		return
	}
	if upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if upload.ProjectID != project.ID || upload.UploadedBy != user.ID {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	// Claim the session for the duration of this chunk. Everything below —
	// the storage write included — mutates shared state that the offset swap
	// alone cannot protect, because the bytes reach the store before the swap
	// is attempted.
	lease, err := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrUploadBusy):
			http.Error(w, "another request is writing to this upload", http.StatusConflict)
		case errors.Is(err, repository.ErrOffsetConflict):
			http.Error(w, "upload not found", http.StatusNotFound)
		default:
			http.Error(w, "failed to lock upload", http.StatusInternalServerError)
		}
		return
	}
	// Released on every path except a hand-off to publication, which owns the
	// lease from then on. A crash instead leaves it to expire, which is why
	// the lease has a TTL at all.
	handedOff := false
	defer func() {
		if !handedOff {
			_ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease)
		}
	}()

	// Re-read under the lease: the offset checked below must be the one no
	// other request can move while this chunk is in flight.
	upload, err = h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil || upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if h.uploadTTL > 0 && time.Since(upload.UpdatedAt) > h.uploadTTL {
		h.discardUpload(r.Context(), upload)
		http.Error(w, "upload expired", http.StatusNotFound)
		return
	}

	// Settings apply immediately. A session created before an administrator
	// tightens the policy must not be a way to publish its now-disallowed name.
	// This runs before any body read or offset write, so a rejected PATCH is
	// safely resumable if the policy is later relaxed again.
	policy := h.settings.UploadPolicy()
	if !policy.Allows(upload.Filename) {
		FileTypeNotAllowed(w, upload.Filename, policy)
		return
	}

	// Validate offset
	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset != upload.OffsetBytes {
		http.Error(w, "offset mismatch", http.StatusConflict)
		return
	}

	// Validate content type
	if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
		http.Error(w, "invalid content type", http.StatusUnsupportedMediaType)
		return
	}
	handedOff = h.uploadStaged(w, r, project, upload, lease)
}

// Cancel cancels an upload
func (h *UploadHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}

	uploadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "invalid upload ID", http.StatusBadRequest)
		return
	}

	upload, err := h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil {
		http.Error(w, "failed to get upload", http.StatusInternalServerError)
		return
	}
	if upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if upload.ProjectID != project.ID || upload.UploadedBy != user.ID {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}

	lease, err := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrUploadBusy):
			http.Error(w, "another request is writing to this upload", http.StatusConflict)
		case errors.Is(err, repository.ErrOffsetConflict):
			http.Error(w, "upload not found", http.StatusNotFound)
		default:
			http.Error(w, "failed to lock upload", http.StatusInternalServerError)
		}
		return
	}
	defer func() { _ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease) }()

	// Re-read under the lease so a cancellation cannot delete a session that a
	// PATCH acquired between the initial lookup and this claim.
	upload, err = h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil || upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	h.discardUpload(r.Context(), upload)

	w.WriteHeader(http.StatusNoContent)
}

// setTusHeaders sets TUS protocol headers
func (h *UploadHandler) setTusHeaders(w http.ResponseWriter) {
	w.Header().Set("Tus-Resumable", tusVersion)
	w.Header().Set("Tus-Version", tusVersion)
	if max := h.maxFileSize(); max > 0 {
		w.Header().Set("Tus-Max-Size", strconv.FormatInt(max, 10))
	}
	extensions := "creation,termination"
	if h.uploadTTL > 0 {
		extensions += ",expiration"
	}
	w.Header().Set("Tus-Extension", extensions)
}

func (h *UploadHandler) setUploadExpiry(w http.ResponseWriter, upload *model.IncompleteUpload) {
	if h.uploadTTL > 0 && upload.OffsetBytes < upload.SizeBytes {
		w.Header().Set("Upload-Expires", upload.UpdatedAt.Add(h.uploadTTL).UTC().Format(http.TimeFormat))
	}
}

// setPublishedHeaders names the file an upload became. A nil file means the
// publication is still running; the client polls HEAD until these appear.
func setPublishedHeaders(w http.ResponseWriter, file *model.File) {
	if file == nil {
		return
	}
	w.Header().Set("X-File-Id", file.ID.String())
	w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(file.Name)))
}

// parseUploadMetadata parses the Upload-Metadata header
func parseUploadMetadata(header string) (map[string]string, error) {
	metadata := make(map[string]string)
	if header == "" {
		return metadata, nil
	}
	if len(header) > 8192 {
		return nil, fmt.Errorf("upload metadata exceeds 8 KiB")
	}

	pairs := strings.Split(header, ",")
	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		parts := strings.SplitN(pair, " ", 2)
		key := parts[0]
		if key == "" || strings.IndexFunc(key, func(r rune) bool { return r <= 32 || r >= 127 }) >= 0 {
			return nil, fmt.Errorf("invalid metadata key")
		}
		if _, exists := metadata[key]; exists {
			return nil, fmt.Errorf("duplicate metadata key")
		}
		encoded := ""
		if len(parts) == 2 {
			encoded = parts[1]
		}
		value, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("decoding upload metadata: %w", err)
		}

		metadata[key] = string(value)
	}

	return metadata, nil
}

// recordUploadFailure counts an upload the server could not accept.
//
// Only 5xx. A 4xx is the client being told something true — a duplicate name, a
// bad offset, a file over the limit — and counting those as failures would make
// the rate track how often people make mistakes rather than whether this
// instance is working, which is the opposite of an alert.
func recordUploadFailure(protocol string, status int) {
	if status < 500 {
		return
	}
	metrics.UploadOperations.WithLabelValues(protocol, "failure").Inc()
}
