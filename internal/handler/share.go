package handler

import (
	"archive/zip"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxPasswordFailures   = 5
	passwordFailureWindow = time.Minute
)

// ShareHandler handles share link endpoints
type ShareHandler struct {
	shareRepo       *repository.ShareRepository
	fileRepo        *repository.FileRepository
	folderRepo      *repository.FolderRepository
	projectRepo     *repository.ProjectRepository
	deletions       *repository.ObjectDeletionRepository
	storageManager  *storage.Manager
	auditService    *service.AuditService
	settings        *service.SettingsService
	limits          *service.LimitsService
	logger          *slog.Logger
	passwordLimiter *ratelimit.Limiter
	dropLimiter     *ratelimit.Limiter
}

// NewShareHandler creates a new ShareHandler
func NewShareHandler(
	shareRepo *repository.ShareRepository,
	fileRepo *repository.FileRepository,
	folderRepo *repository.FolderRepository,
	projectRepo *repository.ProjectRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	settings *service.SettingsService,
	limits *service.LimitsService,
	deletions *repository.ObjectDeletionRepository,
	// dropLimiter bounds anonymous uploads through a public file-drop link.
	// Built by the caller so every limit in the process comes from one place.
	dropLimiter *ratelimit.Limiter,
	logger *slog.Logger,
) *ShareHandler {
	return &ShareHandler{
		shareRepo:       shareRepo,
		fileRepo:        fileRepo,
		folderRepo:      folderRepo,
		projectRepo:     projectRepo,
		deletions:       deletions,
		storageManager:  storageManager,
		auditService:    auditService,
		settings:        settings,
		limits:          limits,
		logger:          logger.With("component", "share_handler"),
		passwordLimiter: ratelimit.New(maxPasswordFailures, passwordFailureWindow),
		dropLimiter:     dropLimiter,
	}
}

// linksEnabled reports whether public share links are switched on. When an
// administrator turns them off, existing links stop resolving too — a
// half-off switch that leaves old links working is not a switch.
func (h *ShareHandler) linksEnabled() bool {
	return h.settings.Get().ShareLinksEnabled
}

// RegisterProjectRoutes registers project-level share routes
func (h *ShareHandler) RegisterProjectRoutes(r chi.Router) {
	r.Post("/", h.Create)
	r.Get("/", h.List)
	r.Delete("/{token}", h.Revoke)
}

// RegisterPublicRoutes registers the anonymous share-link routes.
func (h *ShareHandler) RegisterPublicRoutes(r chi.Router) {
	r.Get("/{token}", h.withPublicLink(service.ShareLinkInfo, h.accessLink))
	r.With(h.limitPasswordVerification).Post("/{token}/verify", h.withPublicLink(service.ShareLinkInfo, h.verifyPassword))
	r.Post("/{token}/upload", h.withPublicLink(service.ShareLinkUpload, h.uploadToLink))
	r.Get("/{token}/download", h.withPublicLink(service.ShareLinkRead, h.downloadLink))
	r.Get("/{token}/contents", h.withPublicLink(service.ShareLinkRead, h.listContents))
	r.Get("/{token}/files/{id}/download", h.withPublicLink(service.ShareLinkRead, h.downloadFile))
}

func (h *ShareHandler) withPublicLink(mode service.PublicShareMode, next func(http.ResponseWriter, *http.Request, *model.ShareLink)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		link, err := service.ResolvePublicShareLink(r.Context(), h.shareRepo, h.settings.Get(), chi.URLParam(r, "token"), mode)
		if err != nil {
			InternalError(w, "failed to get share link")
			return
		}
		if link == nil {
			metrics.ShareAccess.WithLabelValues("not_found").Inc()
			NotFound(w, "share link not found")
			return
		}
		next(w, r, link)
	}
}

func (h *ShareHandler) limitPasswordVerification(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Rate-limit failed verification attempts before resolving the token.
		if h.linksEnabled() && !h.passwordLimiter.Permitted(chi.URLParam(r, "token")) {
			metrics.ShareAccess.WithLabelValues("rate_limited").Inc()
			TooManyRequests(w, "too many password attempts, try again later")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// CreateShareRequest represents a request to create a share link
type CreateShareRequest struct {
	ResourceType model.ResourceType `json:"resource_type"`
	ResourceID   uuid.UUID          `json:"resource_id"`
	Password     string             `json:"password,omitempty"`
	ExpiresAt    *time.Time         `json:"expires_at,omitempty"`
	MaxDownloads *int               `json:"max_downloads,omitempty"`
	// AllowUpload makes a folder link a file drop. Ignored for files.
	AllowUpload bool `json:"allow_upload,omitempty"`
}

// Create creates a new share link
func (h *ShareHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	// Policy is enforced here, not in the dialog: the UI only decides what to
	// offer, and a direct API call must not be able to bypass it.
	if !h.linksEnabled() {
		Forbidden(w, "public share links are disabled")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	var req CreateShareRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	cfg := h.settings.Get()
	if cfg.ShareRequirePassword && req.Password == "" {
		BadRequest(w, "a password is required on share links")
		return
	}

	if req.AllowUpload {
		if !cfg.ShareAllowUploadLinks {
			Forbidden(w, "file-drop links are disabled")
			return
		}
		if req.ResourceType != model.ResourceTypeFolder {
			BadRequest(w, "only a folder link can accept uploads")
			return
		}
	}

	// Clamp to the administrator's maximum. Asking for longer — or for no
	// expiry at all — yields the cap rather than an error.
	req.ExpiresAt = h.settings.ShareExpiry(req.ExpiresAt)

	if !req.ResourceType.IsValid() {
		BadRequest(w, "invalid resource type")
		return
	}

	// Verify resource exists and belongs to project
	switch req.ResourceType {
	case model.ResourceTypeFile:
		file, err := h.fileRepo.GetByID(r.Context(), req.ResourceID)
		if err != nil {
			InternalError(w, "failed to get file")
			return
		}
		if file == nil {
			NotFound(w, "file not found")
			return
		}
		folder, err := h.folderRepo.GetByID(r.Context(), file.FolderID)
		if err != nil || folder == nil || folder.ProjectID != project.ID {
			NotFound(w, "file not found")
			return
		}
	case model.ResourceTypeFolder:
		folder, err := h.folderRepo.GetByID(r.Context(), req.ResourceID)
		if err != nil {
			InternalError(w, "failed to get folder")
			return
		}
		if folder == nil || folder.ProjectID != project.ID {
			NotFound(w, "folder not found")
			return
		}
	}

	token, err := generateShareToken()
	if err != nil {
		InternalError(w, "failed to create share link")
		return
	}

	share := &model.ShareLink{
		Token:        token,
		ResourceType: req.ResourceType,
		ResourceID:   req.ResourceID,
		ExpiresAt:    req.ExpiresAt,
		MaxDownloads: req.MaxDownloads,
		AllowUpload:  req.AllowUpload,
		CreatedBy:    user.ID,
		IsActive:     true,
	}

	// Hash password if provided
	if req.Password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
		if err != nil {
			InternalError(w, "failed to hash password")
			return
		}
		hashStr := string(hash)
		share.PasswordHash = &hashStr
	}

	if err := h.shareRepo.Create(r.Context(), share); err != nil {
		InternalError(w, "failed to create share link")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "share.create",
		ResourceType: string(req.ResourceType),
		ResourceID:   req.ResourceID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"has_password": req.Password != ""},
	})

	share.HasPassword = share.PasswordHash != nil
	Created(w, share)
}

// List lists share links for a project
func (h *ShareHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	shares, err := h.shareRepo.ListByProject(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to list share links")
		return
	}

	Success(w, shares)
}

// Revoke revokes a share link
func (h *ShareHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	token := chi.URLParam(r, "token")

	share, err := h.shareRepo.GetByToken(r.Context(), token)
	if err != nil {
		InternalError(w, "failed to get share link")
		return
	}
	if share == nil || share.ProjectID != project.ID {
		NotFound(w, "share link not found")
		return
	}

	if err := h.shareRepo.Revoke(r.Context(), token); err != nil {
		InternalError(w, "failed to revoke share link")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "share.revoke",
		ResourceType: string(share.ResourceType),
		ResourceID:   share.ResourceID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"has_password": share.PasswordHash != nil},
	})

	NoContent(w)
}

// ShareAccessResponse represents the response for accessing a share
type ShareAccessResponse struct {
	ResourceType  model.ResourceType `json:"resource_type"`
	Name          string             `json:"name"`
	Size          int64              `json:"size,omitempty"`
	MimeType      string             `json:"mime_type,omitempty"`
	RequireAuth   bool               `json:"require_auth"`
	ExpiresAt     *time.Time         `json:"expires_at,omitempty"`
	DownloadsLeft *int               `json:"downloads_left,omitempty"`
	// AllowUpload tells the public page it may offer a drop zone.
	AllowUpload bool `json:"allow_upload"`
}

func (h *ShareHandler) accessLink(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	response := &ShareAccessResponse{
		ResourceType: share.ResourceType,
		RequireAuth:  share.HasPassword,
		ExpiresAt:    share.ExpiresAt,
		AllowUpload:  share.AllowUpload,
	}

	if share.MaxDownloads != nil {
		remaining := *share.MaxDownloads - share.DownloadCount
		response.DownloadsLeft = &remaining
	}

	// A protected link reveals nothing about what it points at until the
	// password is supplied. Without this, the name, size and type of every
	// password-protected file were readable by anyone holding the URL.
	if share.HasPassword && !h.validateSharePassword(w, r, share) {
		return
	}

	switch share.ResourceType {
	case model.ResourceTypeFile:
		file, err := h.fileRepo.GetByID(r.Context(), share.ResourceID)
		if err != nil || file == nil {
			NotFound(w, "file not found")
			return
		}
		response.Name = file.Name
		response.Size = file.SizeBytes
		response.MimeType = file.MimeType
	case model.ResourceTypeFolder:
		folder, err := h.folderRepo.GetByID(r.Context(), share.ResourceID)
		if err != nil || folder == nil {
			NotFound(w, "folder not found")
			return
		}
		response.Name = folder.Name
	}

	metrics.ShareAccess.WithLabelValues("success").Inc()
	Success(w, response)
}

// VerifyPasswordRequest represents a password verification request
type VerifyPasswordRequest struct {
	Password string `json:"password"`
}

func (h *ShareHandler) verifyPassword(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	if share.PasswordHash == nil {
		// No password required
		Success(w, map[string]bool{"valid": true})
		return
	}

	var req VerifyPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(*share.PasswordHash), []byte(req.Password)); err != nil {
		h.passwordLimiter.Record(share.Token)
		metrics.ShareAccess.WithLabelValues("invalid_password").Inc()
		Success(w, map[string]bool{"valid": false})
		return
	}

	Success(w, map[string]bool{"valid": true})
}

func (h *ShareHandler) downloadLink(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	if !h.validateSharePassword(w, r, share) {
		return
	}

	if share.ResourceType == model.ResourceTypeFolder {
		h.downloadFolder(w, r, share)
		return
	}

	result, err := h.fileRepo.GetFileWithProject(r.Context(), share.ResourceID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if result == nil {
		NotFound(w, "file not found")
		return
	}
	file := result.File
	project := result.Project

	h.serveSharedFile(w, r, share, file, project, "file", file.ID,
		model.JSONB{"file_name": file.Name})
}

func (h *ShareHandler) listContents(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	if share.ResourceType != model.ResourceTypeFolder {
		BadRequest(w, "share link is not a folder")
		return
	}

	if !h.validateSharePassword(w, r, share) {
		return
	}

	targetFolder, ok := h.resolveSharedFolder(w, r, share)
	if !ok {
		return
	}

	folders, err := h.folderRepo.ListByParent(r.Context(), targetFolder.ProjectID, &targetFolder.ID)
	if err != nil {
		InternalError(w, "failed to list folders")
		return
	}

	files, err := h.fileRepo.ListByFolder(r.Context(), targetFolder.ID)
	if err != nil {
		InternalError(w, "failed to list files")
		return
	}

	result := &FolderContents{
		Folder:  targetFolder,
		Folders: folders,
		Files:   files,
	}

	Success(w, result)
}

func (h *ShareHandler) downloadFile(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	fileIDStr := chi.URLParam(r, "id")
	fileID, err := uuid.Parse(fileIDStr)
	if err != nil {
		BadRequest(w, "invalid file id")
		return
	}

	if share.ResourceType != model.ResourceTypeFolder {
		BadRequest(w, "share link is not a folder")
		return
	}

	if !h.validateSharePassword(w, r, share) {
		return
	}

	rootFolder, err := h.folderRepo.GetByID(r.Context(), share.ResourceID)
	if err != nil || rootFolder == nil {
		NotFound(w, "folder not found")
		return
	}

	file, err := h.fileRepo.GetByID(r.Context(), fileID)
	if err != nil || file == nil {
		NotFound(w, "file not found")
		return
	}

	fileFolder, err := h.folderRepo.GetByID(r.Context(), file.FolderID)
	if err != nil || fileFolder == nil {
		NotFound(w, "file not found")
		return
	}
	if fileFolder.ProjectID != rootFolder.ProjectID || !isPathWithin(rootFolder.Path, fileFolder.Path) {
		Forbidden(w, "file not in share")
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), rootFolder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to get project")
		return
	}

	h.serveSharedFile(w, r, share, file, project, "file", file.ID,
		model.JSONB{"file_name": file.Name})
}

// sharePresignTTL bounds how long a redirect handed to an anonymous visitor
// stays usable.
//
// It used to be an hour. A presigned URL is a bearer credential to the object
// that the server cannot withdraw, so an hour meant revoking a link left a
// working download in the wild for an hour after the revoke. Two minutes is
// generous for a browser following a redirect and short enough that revocation
// takes effect at human speed.
const sharePresignTTL = 2 * time.Minute

// serveSharedFile sends one file to an anonymous share visitor, counting the
// download and recording the access.
//
// The choice between streaming and redirecting is a security decision, not a
// performance one:
//
//   - A link with a download limit is always streamed. The counter is only
//     enforceable on the path the bytes actually take; hand out a presigned URL
//     and it can be fetched repeatedly without passing the server again, so a
//     max_downloads=1 link served unlimited downloads for the life of the URL.
//   - A password-protected link is always streamed. The browser sends the
//     password in a header and cannot follow a cross-origin redirect without
//     CORS on the bucket, and the URL would outlive the password check.
//
// Everything else may redirect, which keeps large public downloads off the
// server, bounded by sharePresignTTL.
func (h *ShareHandler) serveSharedFile(
	w http.ResponseWriter,
	r *http.Request,
	share *model.ShareLink,
	file *model.File,
	project *model.Project,
	resourceType string,
	resourceID uuid.UUID,
	metadata model.JSONB,
) {
	backend := h.storageManager.GetBackendForProject(project)
	if r.URL.Query().Get("archive") != "" {
		if serveArchive(w, r, file, backend, func(entry string) bool {
			if !h.countDownload(w, r, share) {
				return false
			}
			metadata["entry_path"] = entry
			metadata["file_id"] = file.ID.String()
			h.logShareAccess(r, share, project, resourceType, resourceID, metadata)
			return true
		}) {
			return
		}
	}

	// A redirect is only safe when the URL it hands out actually stops working.
	// The local backend builds a static path under a configured base URL and
	// ignores the requested lifetime, so redirecting to it would leak a
	// permanent unauthenticated link that survives expiry, revocation and the
	// kill switch. Such backends stream instead.
	url := ""
	if r.URL.Query().Get("preview") != "1" && !share.HasPassword && share.MaxDownloads == nil && storage.CanExpirePresignedURLs(backend) {
		var err error
		url, err = backend.GetPresignedURL(r.Context(), file.StorageKey, file.Name, sharePresignTTL)
		if err != nil {
			// A backend that cannot presign is not an error; fall back to
			// streaming.
			url = ""
		}
	}

	if url == "" {
		reader, err := backend.Get(r.Context(), file.StorageKey)
		if err != nil {
			InternalError(w, "failed to get file")
			return
		}
		defer func() { _ = reader.Close() }()

		if !h.countDownload(w, r, share) {
			return
		}
		h.logShareAccess(r, share, project, resourceType, resourceID, metadata)

		w.Header().Set("Content-Type", file.MimeType)
		w.Header().Set("Content-Disposition", storage.AttachmentDisposition(file.Name))

		if seeker, ok := reader.(io.ReadSeeker); ok {
			http.ServeContent(w, r, file.Name, file.UpdatedAt, seeker)
		} else {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", file.SizeBytes))
			if _, err := io.Copy(w, reader); err != nil {
				h.logger.Warn("share download interrupted",
					"trace_id", middleware.GetTraceID(r.Context()),
					"share_id", share.ID,
					"file_id", file.ID,
					"error", err,
				)
			}
		}
		return
	}

	if !h.countDownload(w, r, share) {
		return
	}
	h.logShareAccess(r, share, project, resourceType, resourceID, metadata)

	http.Redirect(w, r, url, http.StatusTemporaryRedirect)
}

// countDownload reserves one download while the link is still usable. It writes
// the response and returns false when the caller must stop.
func (h *ShareHandler) countDownload(w http.ResponseWriter, r *http.Request, share *model.ShareLink) bool {
	ok, err := h.shareRepo.TryIncrementDownloadCount(r.Context(), share.ID)
	if err != nil {
		h.logger.Error("failed to reserve a share download",
			"trace_id", middleware.GetTraceID(r.Context()),
			"share_id", share.ID,
			"error", err,
		)
		InternalError(w, "failed to process download")
		return false
	}
	if !ok {
		NotFound(w, "share link not found")
		return false
	}
	return true
}

func (h *ShareHandler) logShareAccess(
	r *http.Request,
	share *model.ShareLink,
	project *model.Project,
	resourceType string,
	resourceID uuid.UUID,
	metadata model.JSONB,
) {
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       nil,
		Action:       "share.access",
		ResourceType: resourceType,
		ResourceID:   resourceID,
		ProjectID:    project.ID,
		Metadata:     metadata,
	})
}

func (h *ShareHandler) downloadFolder(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	targetFolder, ok := h.resolveSharedFolder(w, r, share)
	if !ok {
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), targetFolder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to get project")
		return
	}

	files, err := h.fileRepo.ListByFolderPath(r.Context(), targetFolder.ProjectID, targetFolder.Path)
	if err != nil {
		InternalError(w, "failed to list folder files")
		return
	}

	if len(files) == 0 {
		// Empty folder - no download to count
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", storage.AttachmentDisposition(targetFolder.Name+".zip"))
		zipWriter := zip.NewWriter(w)
		// An empty archive is one end-of-central-directory record; if writing
		// even that failed the response is already broken and beyond help.
		_ = zipWriter.Close()
		return
	}

	zipName := targetFolder.Name
	if zipName == "" {
		zipName = "folder"
	}

	backend := h.storageManager.GetBackendForProject(project)
	var zipWriter *zip.Writer

	for i, file := range files {
		reader, err := backend.Get(r.Context(), file.StorageKey)
		if err != nil {
			if i == 0 {
				InternalError(w, "failed to get file")
			}
			return
		}

		if i == 0 {
			if !h.countDownload(w, r, share) {
				_ = reader.Close()
				return
			}
			h.logShareAccess(r, share, project, "folder", targetFolder.ID,
				model.JSONB{"folder_id": targetFolder.ID.String(), "folder_name": targetFolder.Name})

			// Closing the ZIP writes to the response, so create it only after
			// opening the first file and reserving a download.
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", storage.AttachmentDisposition(zipName+".zip"))
			zipWriter = zip.NewWriter(w)
			defer func() { _ = zipWriter.Close() }()
		}

		relativeDir := strings.TrimPrefix(file.FolderPath, targetFolder.Path)
		relativeDir = strings.TrimPrefix(relativeDir, "/")
		zipPath := path.Join(relativeDir, file.Name)
		zipPath = strings.TrimPrefix(zipPath, "/")
		if zipPath == "" {
			zipPath = file.Name
		}

		entry, err := zipWriter.Create(zipPath)
		if err != nil {
			_ = reader.Close()
			return
		}

		_, err = io.Copy(entry, reader)
		_ = reader.Close()
		if err != nil {
			return
		}
	}
}

// resolveSharedFolder returns the share root or a requested descendant. The
// repository omits deleted folders. The path check rejects folders from another
// project or from outside the shared subtree.
func (h *ShareHandler) resolveSharedFolder(w http.ResponseWriter, r *http.Request, share *model.ShareLink) (*model.Folder, bool) {
	rootFolder, err := h.folderRepo.GetByID(r.Context(), share.ResourceID)
	if err != nil || rootFolder == nil {
		NotFound(w, "folder not found")
		return nil, false
	}

	folderIDStr := r.URL.Query().Get("folder_id")
	if folderIDStr == "" {
		return rootFolder, true
	}

	folderID, err := uuid.Parse(folderIDStr)
	if err != nil {
		BadRequest(w, "invalid folder id")
		return nil, false
	}

	folder, err := h.folderRepo.GetByID(r.Context(), folderID)
	if err != nil || folder == nil {
		NotFound(w, "folder not found")
		return nil, false
	}
	if folder.ProjectID != rootFolder.ProjectID || !isPathWithin(rootFolder.Path, folder.Path) {
		Forbidden(w, "folder not in share")
		return nil, false
	}

	return folder, true
}

func (h *ShareHandler) validateSharePassword(w http.ResponseWriter, r *http.Request, share *model.ShareLink) bool {
	if !share.HasPassword {
		return true
	}

	if !h.passwordLimiter.Permitted(share.Token) {
		metrics.SharePasswordAttempts.WithLabelValues("rate_limited").Inc()
		TooManyRequests(w, "too many password attempts, try again later")
		return false
	}

	password := r.Header.Get("X-Share-Password")
	if password == "" {
		metrics.SharePasswordAttempts.WithLabelValues("missing").Inc()
		Unauthorized(w, "password required (use X-Share-Password header)")
		return false
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*share.PasswordHash), []byte(password)); err != nil {
		h.passwordLimiter.Record(share.Token)
		metrics.SharePasswordAttempts.WithLabelValues("failure").Inc()
		Unauthorized(w, "invalid password")
		return false
	}

	metrics.SharePasswordAttempts.WithLabelValues("success").Inc()
	return true
}

func isPathWithin(rootPath, targetPath string) bool {
	if rootPath == "/" {
		return strings.HasPrefix(targetPath, "/")
	}
	if targetPath == rootPath {
		return true
	}
	return strings.HasPrefix(targetPath, rootPath+"/")
}

// generateShareToken returns an unguessable, URL-safe token for a public
// share link. 32 bytes of entropy makes the /s/{token} namespace
// impractical to enumerate.
func generateShareToken() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(cryptoRand.Reader, b); err != nil {
		return "", fmt.Errorf("failed to generate share token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
