package handler

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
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
	uploadPartRepo *repository.UploadPartRepository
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
	uploadPartRepo *repository.UploadPartRepository,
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
		uploadPartRepo: uploadPartRepo,
		storageManager: storageManager,
		auditService:   auditService,
		settings:       settings,
		authorizer:     authorizer,
		limits:         limits,
		uploadTTL:      uploadTTL,
		logger:         logger.With("component", "upload_handler"),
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

// TUS Protocol version
const tusVersion = "1.0.0"

// uploadLeaseTTL bounds how long one chunk may hold a session before another
// request may take it over. Long enough for a slow client to finish a chunk on
// a bad connection, short enough that a server killed mid-write does not
// strand the upload for a noticeable time.
const uploadLeaseTTL = 5 * time.Minute

const minS3PartSize = int64(5 * 1024 * 1024)

// uploadStatusFinalizing marks a session whose every byte is already in
// storage. See repository.IncompleteUploadRepository.BeginFinalizing.
const uploadStatusFinalizing = "finalizing"

func (h *UploadHandler) tempUploadPath(id uuid.UUID) string {
	return filepath.Join(os.TempDir(), "filemonk_uploads", id.String())
}

func (h *UploadHandler) ensureTempDir() error {
	return os.MkdirAll(filepath.Join(os.TempDir(), "filemonk_uploads"), 0755)
}

const cleanupIntervalNanos = int64(5 * time.Minute)

const (
	expiredUploadCleanupBatch   = 20
	expiredUploadCleanupLease   = 30 * time.Minute
	expiredUploadCleanupTimeout = time.Minute
)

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
	cutoff := time.Now().Add(-h.uploadTTL)
	expired, token, err := h.uploadRepo.ClaimExpired(ctx, cutoff, expiredUploadCleanupBatch, expiredUploadCleanupLease)
	if err != nil {
		h.logger.Error("failed to claim expired uploads for cleanup", "error", err)
		return
	}
	for _, claimed := range expired {
		upload := &claimed.Upload
		cleanupCtx, cancel := context.WithTimeout(ctx, expiredUploadCleanupTimeout)
		completedFile, err := h.cleanupExpiredUpload(cleanupCtx, upload, claimed.Backend)
		if err != nil {
			cancel()
			h.logger.Warn("failed to clean expired upload; it will be retried", "upload", upload.ID, "error", err)
			continue
		}
		cancel()
		if err := os.Remove(h.tempUploadPath(upload.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			h.logger.Warn("failed to remove expired upload scratch file; it will be retried", "upload", upload.ID, "error", err)
			continue
		}
		if err := h.uploadRepo.DeleteClaimed(ctx, upload.ID, token); err != nil {
			h.logger.Warn("failed to remove cleaned expired upload; cleanup is safe to retry", "upload", upload.ID, "error", err)
			continue
		}
		if completedFile != nil {
			h.metrics.completed(upload.ID, completedFile.SizeBytes)
		} else {
			h.metrics.discarded(upload.ID)
		}
		h.metrics.forget(upload.ID)
	}
}

func (h *UploadHandler) cleanupExpiredUpload(ctx context.Context, upload *model.IncompleteUpload, backendName model.StorageBackend) (*model.File, error) {
	var completedFile *model.File
	if upload.Status == uploadStatusFinalizing {
		if file, err := h.fileRepo.GetByID(ctx, upload.ID); err == nil {
			completedFile = file
		} else {
			return nil, fmt.Errorf("failed to check finalized upload: %w", err)
		}
	}
	backend := h.storageManager.GetBackend(backendName)
	if backend == nil {
		return nil, fmt.Errorf("storage backend %q is not configured", backendName)
	}

	// A session that expired while finalizing may already have a complete
	// object: its bytes are all in storage and, for a multipart upload, the
	// upload id that produced it is spent — so aborting it does nothing and
	// deleting the row was the last thing that knew the object was there.
	// The bytes would then sit in the bucket, referenced by nothing, billed
	// for forever.
	//
	// Unless a file row already points at them. A crash between publishing
	// the row and clearing the session leaves exactly that, and those bytes
	// are a live file, not debris.
	if upload.Status == uploadStatusFinalizing {
		if completedFile == nil {
			if err := backend.Delete(ctx, upload.StorageKey); err != nil {
				return nil, fmt.Errorf("failed to delete orphaned finalized object: %w", err)
			}
		}
	}

	if upload.MultipartUploadID == nil {
		return completedFile, nil
	}
	if multipartBackend, ok := backend.(storage.MultipartBackend); ok {
		if err := multipartBackend.AbortMultipartUpload(ctx, upload.StorageKey, *upload.MultipartUploadID); err != nil {
			return nil, fmt.Errorf("failed to abort expired multipart upload: %w", err)
		}
	}
	return completedFile, nil
}

// discardUpload throws away an upload session and everything it left behind.
//
// The subtle part is the object. A session in 'finalizing' has every byte in
// storage already, and for a multipart upload the id that produced it is spent
// — so aborting does nothing and deleting the row removes the last thing that
// knew the object was there. Those bytes would sit in the bucket referenced by
// nothing, billed forever, and invisible to the reconciler, which walks rows.
//
// Unless a file row already points at them, in which case they are a live file
// and must not be touched. That is the case a crash between publishing the row
// and clearing the session leaves.
//
// This check lived in the background expiry cleanup and nowhere else, so the
// three places a session is discarded from a request — cancel, and the two
// inline expiry checks on HEAD and PATCH — each leaked. One function now, so
// there is one answer.
func (h *UploadHandler) discardUpload(ctx context.Context, upload *model.IncompleteUpload, project *model.Project) {
	var completedFile *model.File
	if upload.Status == uploadStatusFinalizing {
		if file, err := h.fileRepo.GetByID(ctx, upload.ID); err == nil && file == nil {
			backend := h.storageManager.GetBackendForProject(project)
			_ = backend.Delete(ctx, upload.StorageKey)
		} else if err == nil {
			completedFile = file
		}
	}

	_ = h.abortUpload(ctx, upload, project)
	deleted := h.uploadRepo.Delete(ctx, upload.ID) == nil
	_ = os.Remove(h.tempUploadPath(upload.ID))
	if completedFile != nil {
		h.metrics.completed(upload.ID, completedFile.SizeBytes)
	} else {
		h.metrics.discarded(upload.ID)
	}
	if deleted {
		h.metrics.forget(upload.ID)
	}
}

// CleanupExpired removes expired uploads and aborts multipart uploads.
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

// chunkSize is the browser's preferred PATCH size and the legacy-session cap.
func (h *UploadHandler) chunkSize() int64 {
	return h.settings.Get().ChunkSizeBytes
}

func (h *UploadHandler) multipartPartSize() int64 {
	size := h.chunkSize()
	if size < minS3PartSize {
		return minS3PartSize
	}
	return size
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

	// Validate TUS headers
	if r.Header.Get("Tus-Resumable") != tusVersion {
		h.setTusHeaders(w)
		http.Error(w, "unsupported TUS version", http.StatusPreconditionFailed)
		return
	}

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
		Staged:         true,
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
	if project.StorageQuotaBytes != nil && policyChoice != model.UploadConflictReplace {
		used, err := h.projectRepo.GetStorageUsed(r.Context(), project.ID)
		if err != nil {
			InternalError(w, "failed to check storage quota")
			return
		}
		if used+uploadLength > *project.StorageQuotaBytes {
			http.Error(w, "storage quota exceeded", http.StatusInsufficientStorage)
			return
		}
	}

	if err := h.uploadRepo.Create(r.Context(), upload); err != nil {
		http.Error(w, "failed to create upload", http.StatusInternalServerError)
		return
	}

	h.metrics.created(uploadID)
	if uploadLength == 0 {
		lease, err := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
		if err != nil {
			InternalError(w, "failed to lock empty upload")
			return
		}
		defer func() { _ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease) }()
		if err := h.publishStagedUpload(r.Context(), project, upload, lease, backend); err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
		w.Header().Set("X-File-Id", uploadResultFileID(upload).String())
		w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(upload.Filename)))
		w.Header().Set("Upload-Offset", "0")
	}
	h.setTusHeaders(w)
	w.Header().Set("Location", fmt.Sprintf("/api/v1/projects/%s/upload/%s", project.Slug, uploadID))
	h.setUploadExpiry(w, upload)
	w.WriteHeader(http.StatusCreated)
}

// GetOffset returns the current upload offset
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
				h.setTusHeaders(w)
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
			h.discardUpload(r.Context(), upload, project)
			http.Error(w, "upload expired", http.StatusNotFound)
			return
		}
	}

	if upload.Staged && upload.OffsetBytes == upload.SizeBytes {
		lease, err := h.uploadRepo.AcquireLease(r.Context(), uploadID, uploadLeaseTTL)
		if err != nil {
			http.Error(w, "upload is being finalized", http.StatusConflict)
			return
		}
		defer func() { _ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease) }()
		if err := h.publishStagedUpload(r.Context(), project, upload, lease, h.storageManager.GetBackendForProject(project)); err != nil {
			h.respondUploadPublicationError(w, err)
			return
		}
		w.Header().Set("X-File-Id", uploadResultFileID(upload).String())
		w.Header().Set("Upload-Filename", base64.StdEncoding.EncodeToString([]byte(upload.Filename)))
	}
	h.setTusHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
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
			h.setTusHeaders(w)
			http.Error(w, "another request is writing to this upload", http.StatusConflict)
		case errors.Is(err, repository.ErrOffsetConflict):
			http.Error(w, "upload not found", http.StatusNotFound)
		default:
			http.Error(w, "failed to lock upload", http.StatusInternalServerError)
		}
		return
	}
	// Released on every path. A crash instead leaves it to expire, which is
	// why the lease has a TTL at all.
	defer func() {
		_ = h.uploadRepo.ReleaseLease(context.Background(), uploadID, lease)
	}()

	// Re-read under the lease: the offset checked below must be the one no
	// other request can move while this chunk is in flight.
	upload, err = h.uploadRepo.GetByID(r.Context(), uploadID)
	if err != nil || upload == nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if h.uploadTTL > 0 && time.Since(upload.UpdatedAt) > h.uploadTTL {
		h.discardUpload(r.Context(), upload, project)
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

	// Validate TUS headers
	if r.Header.Get("Tus-Resumable") != tusVersion {
		h.setTusHeaders(w)
		http.Error(w, "unsupported TUS version", http.StatusPreconditionFailed)
		return
	}

	// Validate offset
	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset != upload.OffsetBytes {
		h.setTusHeaders(w)
		http.Error(w, "offset mismatch", http.StatusConflict)
		return
	}

	// Validate content type
	if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
		http.Error(w, "invalid content type", http.StatusUnsupportedMediaType)
		return
	}
	if upload.Staged {
		h.uploadStaged(w, r, project, upload, lease)
		return
	}

	contentLength := r.ContentLength
	if contentLength <= 0 {
		contentLength, err = strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
		if err != nil || contentLength <= 0 {
			http.Error(w, "invalid Content-Length", http.StatusBadRequest)
			return
		}
	}
	maxChunkSize := h.chunkSize()
	if upload.PartSize != nil && *upload.PartSize > 0 {
		maxChunkSize = *upload.PartSize
	}
	if maxChunkSize > 0 && contentLength > maxChunkSize {
		http.Error(w, "chunk exceeds max chunk size", http.StatusRequestEntityTooLarge)
		return
	}

	remaining := upload.SizeBytes - upload.OffsetBytes
	if contentLength > remaining {
		http.Error(w, "chunk exceeds file size", http.StatusBadRequest)
		return
	}

	backend := h.storageManager.GetBackendForProject(project)
	if upload.MultipartUploadID != nil {
		if multipartBackend, ok := backend.(storage.MultipartBackend); ok {
			result, status, message := h.handleMultipartChunk(r.Context(), project, user, upload, lease, multipartBackend, contentLength, r.Body)
			if status != 0 {
				recordUploadFailure("tus", status)
				http.Error(w, message, status)
				return
			}
			h.setTusHeaders(w)
			w.Header().Set("Upload-Offset", strconv.FormatInt(result.newOffset, 10))
			upload.OffsetBytes = result.newOffset
			upload.UpdatedAt = time.Now()
			h.setUploadExpiry(w, upload)
			if result.file != nil {
				w.Header().Set("X-File-Id", result.file.ID.String())
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	result, status, message := h.handleTempChunk(r.Context(), project, user, upload, lease, backend, contentLength, r.Body)
	if status != 0 {
		recordUploadFailure("tus", status)
		http.Error(w, message, status)
		return
	}

	h.setTusHeaders(w)
	w.Header().Set("Upload-Offset", strconv.FormatInt(result.newOffset, 10))
	upload.OffsetBytes = result.newOffset
	upload.UpdatedAt = time.Now()
	h.setUploadExpiry(w, upload)
	if result.file != nil {
		w.Header().Set("X-File-Id", result.file.ID.String())
	}
	w.WriteHeader(http.StatusNoContent)
}

type uploadResult struct {
	newOffset int64
	file      *model.File
}

func (h *UploadHandler) handleMultipartChunk(
	ctx context.Context,
	project *model.Project,
	user *model.User,
	upload *model.IncompleteUpload,
	lease uuid.UUID,
	multipartBackend storage.MultipartBackend,
	contentLength int64,
	body io.Reader,
) (*uploadResult, int, string) {
	if upload.MultipartUploadID == nil {
		return nil, http.StatusInternalServerError, "upload not initialized"
	}

	partSize := h.multipartPartSize()
	if upload.PartSize != nil && *upload.PartSize > 0 {
		partSize = *upload.PartSize
	}

	if partSize < minS3PartSize {
		partSize = minS3PartSize
	}

	if upload.OffsetBytes%partSize != 0 {
		return nil, http.StatusConflict, "offset not aligned to part size"
	}

	if contentLength > partSize {
		return nil, http.StatusRequestEntityTooLarge, "chunk exceeds part size"
	}

	newOffset := upload.OffsetBytes + contentLength
	if contentLength < partSize && newOffset < upload.SizeBytes {
		return nil, http.StatusBadRequest, "chunk too small"
	}

	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to restore checksum"
	}

	// A completed multipart upload cannot be added to: the upload id is spent
	// the moment CompleteMultipartUpload succeeds. Everything after that point
	// — writing the file row, clearing the session — can still fail, and the
	// client's answer to a failure is to re-send the final chunk. That retry
	// used to call UploadPart against the spent id and fail there, before it
	// could reach any of the recovery below, so a session that was one database
	// write from done could never be finished at all.
	//
	// A finalizing session with the object already in place has every byte
	// stored. The resent chunk is needed only to finish the checksum — the
	// persisted hash state deliberately describes just the bytes before it —
	// and what remains to be done is the file row.
	resumingFinalization := false
	if upload.Status == uploadStatusFinalizing && newOffset == upload.SizeBytes {
		exists, err := h.storageManager.GetBackendForProject(project).Exists(ctx, upload.StorageKey)
		if err != nil {
			return nil, http.StatusInternalServerError, "failed to check stored object"
		}
		resumingFinalization = exists
	}

	partNumber := int32(upload.OffsetBytes/partSize) + 1
	limited := io.LimitReader(body, contentLength)
	tee := io.TeeReader(limited, hasher)

	if resumingFinalization {
		if n, err := io.Copy(io.Discard, tee); err != nil || n != contentLength {
			return nil, http.StatusBadRequest, "incomplete chunk received"
		}
	} else {
		etag, err := multipartBackend.UploadPart(ctx, upload.StorageKey, *upload.MultipartUploadID, partNumber, tee, contentLength)
		if err != nil {
			// The client gets a generic message; the operator needs the real
			// one. Without this the only signal is a 500 with no cause
			// anywhere, which is the whole of what an S3 misconfiguration
			// looks like from the outside.
			h.logger.Error("multipart chunk upload failed",
				"upload_id", upload.ID,
				"storage_key", upload.StorageKey,
				"part_number", partNumber,
				"size", contentLength,
				"error", err)
			return nil, http.StatusInternalServerError, "failed to upload chunk"
		}

		if err := h.uploadPartRepo.Upsert(ctx, &model.UploadPart{UploadID: upload.ID, PartNumber: int(partNumber), SizeBytes: contentLength, ETag: etag}); err != nil {
			return nil, http.StatusInternalServerError, "failed to record upload part"
		}
	}

	state, err := h.marshalChecksumState(hasher)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to persist checksum"
	}

	// Not the last chunk: record progress and wait for the next one. The
	// compare-and-swap is kept alongside the lease because a lease can expire
	// mid-chunk and be taken over, and the swap is what stops this request
	// from writing a stale result when it eventually returns.
	if newOffset != upload.SizeBytes {
		if err := h.uploadRepo.AdvanceOffset(ctx, upload.ID, lease, upload.OffsetBytes, newOffset, state); err != nil {
			if errors.Is(err, repository.ErrOffsetConflict) {
				return nil, http.StatusConflict, "upload offset changed; re-read it with HEAD and resume"
			}
			return nil, http.StatusInternalServerError, "failed to update upload offset"
		}
		return &uploadResult{newOffset: newOffset}, 0, ""
	}

	// The last chunk. Every byte is in storage, but the object is not complete
	// and no file row exists yet, so the offset must *not* move to size_bytes
	// until both do. Advancing it first meant a failure below left the session
	// at a terminal offset with nothing left to send and no way to recover.
	if err := h.uploadRepo.BeginFinalizing(ctx, upload.ID, lease, upload.OffsetBytes); err != nil {
		if errors.Is(err, repository.ErrOffsetConflict) {
			return nil, http.StatusConflict, "upload offset changed; re-read it with HEAD and resume"
		}
		return nil, http.StatusInternalServerError, "failed to update upload offset"
	}

	if !resumingFinalization {
		parts, err := h.uploadPartRepo.ListByUploadID(ctx, upload.ID)
		if err != nil {
			return nil, http.StatusInternalServerError, "failed to finalize upload"
		}

		completedParts := make([]storage.CompletedPart, 0, len(parts))
		for _, part := range parts {
			completedParts = append(completedParts, storage.CompletedPart{
				PartNumber: int32(part.PartNumber),
				ETag:       part.ETag,
			})
		}

		if err := multipartBackend.CompleteMultipartUpload(ctx, upload.StorageKey, *upload.MultipartUploadID, completedParts); err != nil {
			return nil, http.StatusInternalServerError, "failed to complete upload"
		}
	}

	checksum := hex.EncodeToString(hasher.Sum(nil))
	file := &model.File{
		ID:             upload.ID,
		FolderID:       upload.FolderID,
		Name:           upload.Filename,
		SizeBytes:      upload.SizeBytes,
		MimeType:       upload.MimeType,
		StorageKey:     upload.StorageKey,
		ChecksumSHA256: checksum,
		Metadata:       model.JSONB{},
		UploadedBy:     upload.UploadedBy,
		ExpiresAt:      h.limits.ExpiresAt(ctx, upload.ProjectID, upload.FolderID, upload.TTLDays),
	}

	if err := h.projectRepo.CreateFileWithinQuota(ctx, project.ID, file, h.fileRepo); err != nil {
		// Finalization is idempotent by construction: the file row carries the
		// upload's own id. A retry after a crash between publishing the row and
		// clearing the session therefore collides with its own earlier success.
		//
		// Treating that as an error was destructive — the branch below deletes
		// the stored object, which would have removed a file that was already
		// published and visible to users.
		if errors.Is(err, repository.ErrQuotaExceeded) {
			return nil, http.StatusInsufficientStorage, "storage quota exceeded"
		}

		if existing, lookupErr := h.fileRepo.GetByID(ctx, upload.ID); lookupErr == nil && existing != nil {
			h.metrics.completed(upload.ID, existing.SizeBytes)
			if err := h.uploadRepo.Delete(ctx, upload.ID); err == nil {
				h.metrics.forget(upload.ID)
			}
			return &uploadResult{newOffset: newOffset, file: existing}, 0, ""
		}

		// Another file already holds this name — not this upload's own earlier
		// success, which the lookup above catches. Uploading over an existing
		// name reported 500 "failed to create file record", which tells the
		// person nothing about the one thing they can act on.
		//
		// Only the status changes. The session and object are preserved exactly
		// as below, because the collision is not necessarily permanent: clear
		// the name and the client can resume the session it already has, which
		// is what a 409 invites someone to do.
		if isDuplicateError(err) {
			return nil, http.StatusConflict, "a file with that name already exists"
		}

		// The object stays put. It is the entire upload, and the multipart id
		// that produced it is spent, so deleting it here — as this used to —
		// threw away the only thing a retry could finish from and left the
		// client re-uploading into an id the store had already closed. The
		// session stays 'finalizing', which is what the retry recognises; if
		// the client never comes back, expiry cleanup removes object and
		// session together.
		return nil, http.StatusInternalServerError, "failed to create file record"
	}

	h.metrics.completed(upload.ID, file.SizeBytes)

	h.auditService.Log(ctx, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.upload",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes},
	})

	if err := h.uploadRepo.Delete(ctx, upload.ID); err == nil {
		h.metrics.forget(upload.ID)
	}

	return &uploadResult{newOffset: newOffset, file: file}, 0, ""
}

func (h *UploadHandler) handleTempChunk(
	ctx context.Context,
	project *model.Project,
	user *model.User,
	upload *model.IncompleteUpload,
	lease uuid.UUID,
	backend storage.Backend,
	contentLength int64,
	body io.Reader,
) (*uploadResult, int, string) {
	if err := h.ensureTempDir(); err != nil {
		return nil, http.StatusInternalServerError, "failed to prepare upload"
	}

	tempPath := h.tempUploadPath(upload.ID)

	// The offset lives in Postgres; the partially assembled bytes live on this
	// server's disk. Those two stores have different lifetimes, and when they
	// disagree the disk is the one telling the truth.
	//
	// Without this check, O_CREATE remade a missing file as an empty one and
	// the seek below opened a hole where the prefix should be. The upload then
	// finished normally: the assembled file was exactly SizeBytes long, so
	// every size check passed, and what got published was the user's tail
	// preceded by however many megabytes of zeros. Silently, permanently, and
	// with a stored checksum computed from the real bytes that nothing ever
	// compares against the object.
	//
	// It takes an ordinary event to reach: a container redeploy mid-upload, a
	// reboot with /tmp on tmpfs, a tmp-reaper aging out a paused upload, or a
	// second replica taking the next chunk. Worse, on a retry after the object
	// was already written, the zero-filled version would overwrite a good one.
	//
	// So the prefix is treated as lost and the session rewinds to zero. The
	// client re-sends from the start, which is the only outcome that can be
	// correct.
	//
	// Shorter than the offset, not merely different from it. A finalization
	// that hashed and wrote the whole file and then failed to store it leaves
	// the scratch file complete while the offset stays where it was — a
	// legitimate resume, and the retry overwrites from the offset anyway.
	// Bytes past what the file needs are ignored: assembly uploads exactly
	// SizeBytes, and every byte below that was written by some chunk.
	openFlags := os.O_WRONLY
	if upload.OffsetBytes == 0 {
		// First chunk. Nothing on disk is expected, and anything that is there
		// is debris from an abandoned attempt at the same id — truncate it
		// rather than append to it.
		openFlags |= os.O_CREATE | os.O_TRUNC
	} else if info, statErr := os.Stat(tempPath); statErr != nil || info.Size() < upload.OffsetBytes {
		onDisk := int64(-1)
		if statErr == nil {
			onDisk = info.Size()
		}
		h.logger.Warn("upload scratch file does not match the recorded offset, rewinding the session",
			"upload_id", upload.ID,
			"recorded_offset", upload.OffsetBytes,
			"bytes_on_disk", onDisk,
		)

		_ = os.Remove(tempPath)
		if err := h.uploadRepo.ResetProgress(ctx, upload.ID, lease); err != nil {
			return nil, http.StatusInternalServerError, "failed to reset the upload"
		}

		// 409 is what TUS defines for an offset the server disagrees with. The
		// client HEADs, learns the offset is 0, and starts again.
		return nil, http.StatusConflict, "upload must restart: the partial upload is no longer on the server"
	}

	tempFile, err := os.OpenFile(tempPath, openFlags, 0640)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to open upload file"
	}
	// The early returns below (offset conflicts, bad chunks) all resume from
	// this file later, so a close error on them costs nothing: the next chunk
	// reopens the file and keeps writing. Only the final-chunk path closes
	// explicitly, where an unflushed byte would corrupt the finished object.
	defer func() { _ = tempFile.Close() }()

	if _, err := tempFile.Seek(upload.OffsetBytes, io.SeekStart); err != nil {
		return nil, http.StatusInternalServerError, "failed to seek upload file"
	}

	hasher, err := h.checksumHasher(upload.ChecksumState)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to restore checksum"
	}

	limited := io.LimitReader(body, contentLength)
	tee := io.TeeReader(limited, hasher)
	written, err := io.CopyN(tempFile, tee, contentLength)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to write chunk"
	}
	if written != contentLength {
		return nil, http.StatusBadRequest, "incomplete chunk received"
	}

	state, err := h.marshalChecksumState(hasher)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to persist checksum"
	}

	newOffset := upload.OffsetBytes + written

	// Not the last chunk: record progress and wait for the next one. The
	// compare-and-swap is kept alongside the lease because a lease can expire
	// mid-chunk and be taken over, and the swap is what stops this request
	// from writing a stale result when it eventually returns.
	if newOffset != upload.SizeBytes {
		if err := h.uploadRepo.AdvanceOffset(ctx, upload.ID, lease, upload.OffsetBytes, newOffset, state); err != nil {
			if errors.Is(err, repository.ErrOffsetConflict) {
				return nil, http.StatusConflict, "upload offset changed; re-read it with HEAD and resume"
			}
			return nil, http.StatusInternalServerError, "failed to update upload offset"
		}
		return &uploadResult{newOffset: newOffset}, 0, ""
	}

	// The last chunk. Every byte is on local disk, but nothing has been put to
	// storage and no file row exists, so the offset must not move to size_bytes
	// until both are done. Advancing it first meant a failure below left the
	// session at a terminal offset: the client had nothing left to send and no
	// way to recover.
	if err := h.uploadRepo.BeginFinalizing(ctx, upload.ID, lease, upload.OffsetBytes); err != nil {
		if errors.Is(err, repository.ErrOffsetConflict) {
			return nil, http.StatusConflict, "upload offset changed; re-read it with HEAD and resume"
		}
		return nil, http.StatusInternalServerError, "failed to update upload offset"
	}

	// Closing is where a buffered write can surface its failure. The offset is
	// final now, so a byte lost here would corrupt the finished object with no
	// path back; the deferred close above is a no-op after this one.
	if err := tempFile.Close(); err != nil {
		return nil, http.StatusInternalServerError, "failed to close upload file"
	}

	assembled, err := os.Open(tempPath)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to open assembled file"
	}
	defer func() { _ = assembled.Close() }()

	err = backend.Put(ctx, upload.StorageKey, assembled, upload.SizeBytes, upload.MimeType)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to save file"
	}

	checksum := hex.EncodeToString(hasher.Sum(nil))
	file := &model.File{
		ID:             upload.ID,
		FolderID:       upload.FolderID,
		Name:           upload.Filename,
		SizeBytes:      upload.SizeBytes,
		MimeType:       upload.MimeType,
		StorageKey:     upload.StorageKey,
		ChecksumSHA256: checksum,
		Metadata:       model.JSONB{},
		UploadedBy:     upload.UploadedBy,
		ExpiresAt:      h.limits.ExpiresAt(ctx, upload.ProjectID, upload.FolderID, upload.TTLDays),
	}

	if err := h.projectRepo.CreateFileWithinQuota(ctx, project.ID, file, h.fileRepo); err != nil {
		// Finalization is idempotent by construction: the file row carries the
		// upload's own id. A retry after a crash between publishing the row and
		// clearing the session therefore collides with its own earlier success.
		//
		// Treating that as an error was destructive — the branch below deletes
		// the stored object, which would have removed a file that was already
		// published and visible to users.
		if errors.Is(err, repository.ErrQuotaExceeded) {
			return nil, http.StatusInsufficientStorage, "storage quota exceeded"
		}

		if existing, lookupErr := h.fileRepo.GetByID(ctx, upload.ID); lookupErr == nil && existing != nil {
			h.metrics.completed(upload.ID, existing.SizeBytes)
			if err := h.uploadRepo.Delete(ctx, upload.ID); err == nil {
				h.metrics.forget(upload.ID)
			}
			return &uploadResult{newOffset: newOffset, file: existing}, 0, ""
		}

		// Best-effort cleanup: Put failed mid-write and may have left bytes
		// at this key. A retry of the same session overwrites the same key,
		// so a failed delete here costs at most a stale partial object.
		_ = backend.Delete(context.Background(), upload.StorageKey)

		// See the multipart path: a name already taken is something the caller
		// can fix, so say so rather than reporting a server error.
		if isDuplicateError(err) {
			return nil, http.StatusConflict, "a file with that name already exists"
		}

		return nil, http.StatusInternalServerError, "failed to create file record"
	}

	h.auditService.Log(ctx, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.upload",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes},
	})

	h.metrics.completed(upload.ID, file.SizeBytes)
	if err := h.uploadRepo.Delete(ctx, upload.ID); err == nil {
		h.metrics.forget(upload.ID)
	}
	_ = os.Remove(tempPath)

	return &uploadResult{newOffset: newOffset, file: file}, 0, ""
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
			h.setTusHeaders(w)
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
	h.discardUpload(r.Context(), upload, project)

	h.setTusHeaders(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *UploadHandler) abortUpload(ctx context.Context, upload *model.IncompleteUpload, project *model.Project) error {
	if upload == nil || upload.MultipartUploadID == nil {
		return nil
	}
	if project == nil {
		return nil
	}

	backend := h.storageManager.GetBackendForProject(project)
	if multipartBackend, ok := backend.(storage.MultipartBackend); ok {
		return multipartBackend.AbortMultipartUpload(ctx, upload.StorageKey, *upload.MultipartUploadID)
	}

	return nil
}

// setTusHeaders sets TUS protocol headers
func (h *UploadHandler) setTusHeaders(w http.ResponseWriter) {
	w.Header().Set("Tus-Resumable", tusVersion)
	w.Header().Set("Tus-Version", tusVersion)
	if max := h.maxFileSize(); max > 0 {
		w.Header().Set("Tus-Max-Size", strconv.FormatInt(max, 10))
	}
	w.Header().Set("Tus-Extension", "creation,termination")
	if h.uploadTTL > 0 {
		w.Header().Set("Tus-Extension", "creation,termination,expiration")
	}
}

func (h *UploadHandler) setUploadExpiry(w http.ResponseWriter, upload *model.IncompleteUpload) {
	if h.uploadTTL > 0 && upload.OffsetBytes < upload.SizeBytes {
		w.Header().Set("Upload-Expires", upload.UpdatedAt.Add(h.uploadTTL).UTC().Format(http.TimeFormat))
	}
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
//
// Recorded at the two points where a chunk handler returns a status, so every
// failure path inside them is covered without each one having to remember. The
// counter existed with only "created" and "completed", so the shipped
// upload-failure alert selected a label nothing ever emitted.
func recordUploadFailure(protocol string, status int) {
	if status < 500 {
		return
	}
	metrics.UploadOperations.WithLabelValues(protocol, "failure").Inc()
}
