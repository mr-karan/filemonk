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
	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

type PublicContentsRenderer func(http.ResponseWriter, *model.ShareLink, string, listing.Contents, *model.File) error

type ShareHandler struct {
	shareRepo       *repository.ShareRepository
	tree            *repository.TreeStore
	projectRepo     *repository.ProjectRepository
	operations      *files.Operations
	storageManager  *storage.Manager
	auditService    *service.AuditService
	settings        *service.SettingsService
	logger          *slog.Logger
	passwordLimiter *ratelimit.Limiter
	dropLimiter     *ratelimit.Limiter
	renderContents  PublicContentsRenderer
	unlock          ShareUnlock
}

func NewShareHandler(
	operations *files.Operations,
	shareRepo *repository.ShareRepository,
	tree *repository.TreeStore,
	projectRepo *repository.ProjectRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	settings *service.SettingsService,
	dropLimiter, passwordLimiter *ratelimit.Limiter,
	renderContents PublicContentsRenderer,
	unlock ShareUnlock,
	logger *slog.Logger,
) *ShareHandler {
	return &ShareHandler{
		shareRepo:       shareRepo,
		tree:            tree,
		projectRepo:     projectRepo,
		operations:      operations,
		storageManager:  storageManager,
		auditService:    auditService,
		settings:        settings,
		logger:          logger.With("component", "share_handler"),
		passwordLimiter: passwordLimiter,
		dropLimiter:     dropLimiter,
		renderContents:  renderContents,
		unlock:          unlock,
	}
}

// Disabling public links also disables links that already exist.
func (h *ShareHandler) linksEnabled() bool {
	return h.settings.Get().ShareLinksEnabled
}

func (h *ShareHandler) RegisterProjectRoutes(r chi.Router) {
	r.Post("/", h.Create)
	r.Get("/", h.List)
	r.Delete("/{token}", h.Revoke)
}

func (h *ShareHandler) RegisterPublicRoutes(r, uploads chi.Router) {
	r.Get("/{token}", h.withPublicLink(service.ShareLinkInfo, h.accessLink))
	r.With(h.limitPasswordVerification).Post("/{token}/verify", h.withPublicLink(service.ShareLinkInfo, h.verifyPassword))
	uploads.Post("/{token}/upload", h.withPublicLink(service.ShareLinkUpload, h.uploadToLink))
	r.Get("/{token}/download", h.withPublicLink(service.ShareLinkRead, h.downloadLink))
	r.Get("/{token}/contents", h.withPublicLink(service.ShareLinkRead, h.listContents))
	r.Get("/{token}/files/{id}/download", h.withPublicLink(service.ShareLinkRead, h.downloadFile))
}

func (h *ShareHandler) withPublicLink(mode service.PublicShareMode, next func(http.ResponseWriter, *http.Request, *model.ShareLink)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		link, err := service.ResolvePublicShareLink(r.Context(), h.shareRepo.GetByToken, h.settings.Get(), chi.URLParam(r, "token"), mode)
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
		if h.linksEnabled() && !h.passwordLimiter.Permitted(chi.URLParam(r, "token")) {
			metrics.ShareAccess.WithLabelValues("rate_limited").Inc()
			TooManyRequests(w, "too many password attempts, try again later")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type CreateShareRequest struct {
	ResourceType model.ResourceType `json:"resource_type"`
	ResourceID   uuid.UUID          `json:"resource_id"`
	Password     string             `json:"password,omitempty"`
	ExpiresAt    *time.Time         `json:"expires_at,omitempty"`
	MaxDownloads *int               `json:"max_downloads,omitempty"`
	// AllowUpload makes a folder link a file drop. Ignored for files.
	AllowUpload bool `json:"allow_upload,omitempty"`
}

func (h *ShareHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	if !h.linksEnabled() {
		Forbidden(w, "public share links are disabled")
		return
	}

	user := middleware.User(r.Context())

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

	switch req.ResourceType {
	case model.ResourceTypeFile:
		file, err := h.tree.GetProjectFile(r.Context(), req.ResourceID, project.ID)
		if err != nil {
			InternalError(w, "failed to get file")
			return
		}
		if file == nil {
			NotFound(w, "file not found")
			return
		}
	case model.ResourceTypeFolder:
		folder, err := h.tree.GetProjectFolder(r.Context(), req.ResourceID, project.ID)
		if err != nil {
			InternalError(w, "failed to get folder")
			return
		}
		if folder == nil {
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

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		Action:       model.AuditShareCreate,
		ResourceType: string(req.ResourceType),
		ResourceID:   req.ResourceID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"has_password": req.Password != ""},
	})

	share.HasPassword = share.PasswordHash != nil
	Created(w, share)
}

func (h *ShareHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	shares, err := h.shareRepo.ListByProject(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to list share links")
		return
	}

	Success(w, shares)
}

func (h *ShareHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	user := middleware.User(r.Context())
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

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		Action:       model.AuditShareRevoke,
		ResourceType: string(share.ResourceType),
		ResourceID:   share.ResourceID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"has_password": share.PasswordHash != nil},
	})

	NoContent(w)
}

type ShareAccessResponse struct {
	ResourceType  model.ResourceType `json:"resource_type"`
	Name          string             `json:"name"`
	Size          int64              `json:"size,omitempty"`
	MimeType      string             `json:"mime_type,omitempty"`
	RequireAuth   bool               `json:"require_auth"`
	ExpiresAt     *time.Time         `json:"expires_at,omitempty"`
	DownloadsLeft *int               `json:"downloads_left,omitempty"`
	AllowUpload   bool               `json:"allow_upload"`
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

	// A protected link discloses no resource metadata until the visitor
	// supplies the password.
	if share.HasPassword && !h.validateSharePassword(w, r, share) {
		return
	}

	switch share.ResourceType {
	case model.ResourceTypeFile:
		file, ok := h.readLinkedFile(w, r, share)
		if !ok {
			return
		}
		response.Name = file.Name
		response.Size = file.SizeBytes
		response.MimeType = file.MimeType
	case model.ResourceTypeFolder:
		folder, err := h.tree.GetProjectFolder(r.Context(), share.ResourceID, share.ProjectID)
		if err != nil || folder == nil {
			NotFound(w, "folder not found")
			return
		}
		response.Name = folder.Name
	}

	metrics.ShareAccess.WithLabelValues("success").Inc()
	Success(w, response)
}

type VerifyPasswordRequest struct {
	Password string `json:"password"`
}

func (h *ShareHandler) verifyPassword(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	if share.PasswordHash == nil {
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

	h.unlock.setCookie(w, share)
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

	result, err := h.tree.GetFileWithProject(r.Context(), share.ResourceID)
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

	h.serveSharedFile(w, r, share, file, project)
}

func (h *ShareHandler) listContents(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	w.Header().Add("Vary", "Accept")
	html := h.renderContents != nil && r.Header.Get("Accept") == "text/html"
	if share.ResourceType != model.ResourceTypeFolder && !html {
		BadRequest(w, "share link is not a folder")
		return
	}
	if !h.validateSharePassword(w, r, share) {
		return
	}

	if share.ResourceType == model.ResourceTypeFile {
		file, ok := h.readLinkedFile(w, r, share)
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		if err := h.renderContents(w, share, file.Name, listing.Contents{}, file); err != nil {
			h.logger.Error("failed to render public file", "error", err)
			InternalError(w, "could not load this file")
		}
		return
	}

	targetFolder, ok := h.resolveSharedFolder(w, r, share)
	if !ok {
		return
	}

	project, ok := h.linkProject(w, r, share)
	if !ok {
		return
	}
	contents, err := h.operations.ReadFolder(r.Context(), linkActor(r, share), project, targetFolder, true)
	if err != nil {
		writeJSONFileError(w, err, "failed to list folder contents")
		return
	}
	if html {
		w.Header().Set("Cache-Control", "private, no-store")
		if err := h.renderContents(w, share, targetFolder.Name, contents.Contents, nil); err != nil {
			h.logger.Error("failed to render public folder", "error", err)
			InternalError(w, "could not load this folder")
		}
		return
	}

	Success(w, &FolderContents{
		Folder:  targetFolder,
		Folders: contents.Folders,
		Files:   contents.Files,
	})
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

	result, err := h.tree.GetFileWithProject(r.Context(), fileID)
	if err != nil || result == nil {
		NotFound(w, "file not found")
		return
	}
	h.serveSharedFile(w, r, share, result.File, result.Project)
}

func (h *ShareHandler) readLinkedFile(w http.ResponseWriter, r *http.Request, share *model.ShareLink) (*model.File, bool) {
	result, err := h.tree.GetFileWithProject(r.Context(), share.ResourceID)
	if err != nil || result == nil {
		NotFound(w, "file not found")
		return nil, false
	}
	if err := h.operations.ReadFile(r.Context(), linkActor(r, share), result.Project, result.File.ID); err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return nil, false
	}
	return result.File, true
}

func (h *ShareHandler) linkProject(w http.ResponseWriter, r *http.Request, share *model.ShareLink) (*model.Project, bool) {
	project, err := h.projectRepo.GetByID(r.Context(), share.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to get project")
		return nil, false
	}
	return project, true
}

func (h *ShareHandler) serveSharedFile(w http.ResponseWriter, r *http.Request, share *model.ShareLink, file *model.File, project *model.Project) {
	download, err := h.operations.Download(r.Context(), linkActor(r, share), project, file.ID, file.Content(), uuid.Nil)
	if err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return
	}
	serveDownload(w, r, file, download, linkDownload)
}

func (h *ShareHandler) downloadFolder(w http.ResponseWriter, r *http.Request, share *model.ShareLink) {
	targetFolder, ok := h.resolveSharedFolder(w, r, share)
	if !ok {
		return
	}

	project, ok := h.linkProject(w, r, share)
	if !ok {
		return
	}
	actor := linkActor(r, share)
	entries, err := h.operations.LinkFolderFiles(r.Context(), actor, project, targetFolder)
	if err != nil {
		writeJSONFileError(w, err, "failed to list folder files")
		return
	}

	zipName := targetFolder.Name
	if zipName == "" {
		zipName = "folder"
	}

	if len(entries) == 0 {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", storage.AttachmentDisposition(zipName+".zip"))
		zipWriter := zip.NewWriter(w)
		// An empty archive is one end-of-central-directory record; if writing
		// even that failed the response is already broken and beyond help.
		_ = zipWriter.Close()
		return
	}

	backend := h.storageManager.GetBackendForProject(project)
	var zipWriter *zip.Writer

	for i, file := range entries {
		reader, err := backend.Get(r.Context(), file.StorageKey)
		if err != nil {
			if i == 0 {
				InternalError(w, "failed to get file")
			}
			return
		}

		if i == 0 {
			if !writeDownloadRecordError(w, r, h.operations.RecordLinkFolderDownload(r.Context(), actor, project, targetFolder)) {
				_ = reader.Close()
				return
			}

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

func (h *ShareHandler) resolveSharedFolder(w http.ResponseWriter, r *http.Request, share *model.ShareLink) (*model.Folder, bool) {
	folderID := share.ResourceID
	if raw := r.URL.Query().Get("folder_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			BadRequest(w, "invalid folder id")
			return nil, false
		}
		folderID = id
	}

	folder, err := h.tree.GetFolder(r.Context(), folderID)
	if err != nil || folder == nil {
		NotFound(w, "folder not found")
		return nil, false
	}
	return folder, true
}

func (h *ShareHandler) validateSharePassword(w http.ResponseWriter, r *http.Request, share *model.ShareLink) bool {
	if !share.HasPassword || h.unlock.validCookie(r, share) {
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

func generateShareToken() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(cryptoRand.Reader, b); err != nil {
		return "", fmt.Errorf("failed to generate share token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
