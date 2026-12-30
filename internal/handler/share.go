package handler

import (
	"context"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

type PublicContentsRenderer func(http.ResponseWriter, *http.Request, *model.ShareLink, string, listing.Contents, *model.File) error

type ShareHandler struct {
	mail            *service.MailService
	shareRepo       *repository.ShareRepository
	tree            *repository.TreeStore
	projectRepo     *repository.ProjectRepository
	operations      *files.Operations
	settings        *service.SettingsService
	logger          *slog.Logger
	passwordLimiter *ratelimit.Limiter
	dropLimiter     *ratelimit.Limiter
	renderContents  PublicContentsRenderer
	unlock          ShareUnlock
	baseURL         string
}

func NewShareHandler(
	operations *files.Operations,
	shareRepo *repository.ShareRepository,
	tree *repository.TreeStore,
	projectRepo *repository.ProjectRepository,
	settings *service.SettingsService,
	dropLimiter, passwordLimiter *ratelimit.Limiter,
	renderContents PublicContentsRenderer,
	unlock ShareUnlock,
	logger *slog.Logger,
	mail *service.MailService,
	baseURL string,
) *ShareHandler {
	return &ShareHandler{
		baseURL:         strings.TrimSuffix(baseURL, "/"),
		mail:            mail,
		shareRepo:       shareRepo,
		tree:            tree,
		projectRepo:     projectRepo,
		operations:      operations,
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
	r.Delete("/{id}", h.Revoke)
}

func (h *ShareHandler) RegisterPublicRoutes(r, uploads chi.Router, renderZIPError ZIPErrorRenderer) {
	r.Get("/{token}", h.withPublicLink(service.ShareLinkInfo, h.accessLink))
	r.With(h.limitPasswordVerification).Post("/{token}/verify", h.withPublicLink(service.ShareLinkInfo, h.verifyPassword))
	uploads.Post("/{token}/upload", h.withPublicLink(service.ShareLinkUpload, h.uploadToLink))
	r.Get("/{token}/download", h.withPublicLink(service.ShareLinkRead, func(w http.ResponseWriter, r *http.Request, link *model.ShareLink) {
		h.downloadLink(w, r, link, renderZIPError)
	}))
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
			NotFound(w, "share link")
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
	ResourcePath *string            `json:"resource_path,omitempty"`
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
	if !decodeJSON(w, r, &req) {
		return
	}

	if req.ResourcePath != nil {
		var ok bool
		req.ResourceType, req.ResourceID, ok = resourceAtPath(w, r, h.operations, project, *req.ResourcePath, req.ResourceType != "" || req.ResourceID != uuid.Nil)
		if !ok {
			return
		}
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

	if req.MaxDownloads != nil && *req.MaxDownloads <= 0 {
		BadRequest(w, "max_downloads must be greater than zero; omit it for no limit")
		return
	}

	err := h.operations.AuthorizeNewLink(r.Context(), requestActor(r, files.ProjectAccess), project.ID, req.ResourceType, req.AllowUpload)
	if authorization.IsDenied(err) {
		Forbidden(w, "a link cannot give more access than you have")
		return
	}
	if err != nil {
		InternalError(w, "failed to create share link")
		return
	}

	metadata, err := h.tree.ResourceAuditMetadata(r.Context(), project.ID, req.ResourceType, req.ResourceID)
	if err != nil {
		InternalError(w, "failed to get resource")
		return
	}
	if metadata == nil {
		NotFound(w, "resource")
		return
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

	facts := middleware.RequestFacts(r.Context())
	if err := h.shareRepo.Create(r.Context(), share, func(share *model.ShareLink) *model.AuditLog {
		maps.Copy(metadata, share.AuditMetadata())
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareCreate,
			ResourceType: string(req.ResourceType),
			ResourceID:   req.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to create share link")
		return
	}

	share.HasPassword = share.PasswordHash != nil
	share.URL = h.baseURL + "/s/" + share.Token
	Created(w, share)
}

func (h *ShareHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	var shares []*model.ShareLink
	var err error
	query := r.URL.Query()
	byID := query.Has("resource_type") || query.Has("resource_id")
	if query.Has("resource_path") {
		resourceType, resourceID, ok := resourceAtPath(w, r, h.operations, project, query.Get("resource_path"), byID)
		if !ok {
			return
		}
		shares, err = h.shareRepo.ListByResource(r.Context(), project.ID, resourceType, resourceID)
	} else if byID {
		resourceType := model.ResourceType(query.Get("resource_type"))
		resourceID, parseErr := uuid.Parse(query.Get("resource_id"))
		if parseErr != nil || !resourceType.IsValid() {
			BadRequest(w, "resource_type and resource_id must name one file or folder")
			return
		}
		shares, err = h.shareRepo.ListByResource(r.Context(), project.ID, resourceType, resourceID)
	} else {
		shares, err = h.shareRepo.ListByProject(r.Context(), project.ID)
	}
	if err != nil {
		InternalError(w, "failed to list share links")
		return
	}

	List(w, shares, nil)
}

func (h *ShareHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	user := middleware.User(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid share link id")
		return
	}

	share, err := h.shareRepo.GetInProject(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get share link")
		return
	}
	if share == nil {
		NotFound(w, "share link")
		return
	}

	metadata := share.AuditMetadata()
	resource, err := h.tree.ResourceAuditMetadata(r.Context(), project.ID, share.ResourceType, share.ResourceID)
	if err != nil {
		slog.WarnContext(r.Context(), "failed to get revoked link resource", "error", err)
	}
	maps.Copy(metadata, resource)
	facts := middleware.RequestFacts(r.Context())
	if err := h.shareRepo.Revoke(r.Context(), share.ID, func(uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareRevoke,
			ResourceType: string(share.ResourceType),
			ResourceID:   share.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to revoke share link")
		return
	}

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
		if err != nil {
			InternalError(w, "failed to get folder")
			return
		}
		if folder == nil {
			NotFound(w, "folder")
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
	if !decodeJSON(w, r, &req) {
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

func (h *ShareHandler) downloadLink(w http.ResponseWriter, r *http.Request, share *model.ShareLink, renderZIPError ZIPErrorRenderer) {
	if !h.validateSharePassword(w, r, share) {
		return
	}

	if share.ResourceType == model.ResourceTypeFolder {
		h.downloadFolder(w, r, share, renderZIPError)
		return
	}

	result, err := h.tree.GetFileWithProject(r.Context(), share.ResourceID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if result == nil {
		NotFound(w, "file")
		return
	}
	h.serveSharedFile(w, r, share, result)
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
		if err := h.renderContents(w, r, share, file.Name, listing.Contents{}, file); err != nil {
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
	var page *listing.Page
	var contents files.FolderRead
	var err error
	if html {
		contents, err = h.operations.ReadFolder(r.Context(), linkActor(r, share), project, targetFolder, true)
	} else {
		if page, ok = listingPage(w, r); !ok {
			return
		}
		contents, err = h.operations.ReadFolderPage(r.Context(), linkActor(r, share), project, targetFolder, page)
	}
	if err != nil {
		writeJSONFileError(w, err, "failed to list folder contents")
		return
	}
	if html {
		w.Header().Set("Cache-Control", "private, no-store")
		if err := h.renderContents(w, r, share, targetFolder.Name, contents.Contents, nil); err != nil {
			h.logger.Error("failed to render public folder", "error", err)
			InternalError(w, "could not load this folder")
		}
		return
	}

	root := targetFolder
	if targetFolder.ID != share.ResourceID {
		if root, err = h.tree.GetFolder(r.Context(), share.ResourceID); err != nil || root == nil {
			InternalError(w, "failed to get folder")
			return
		}
	}
	SuccessPage(w, linkContents(root.Path, targetFolder, contents), listedPage(contents, page))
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
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if result == nil {
		NotFound(w, "file")
		return
	}
	h.serveSharedFile(w, r, share, result)
}

func (h *ShareHandler) readLinkedFile(w http.ResponseWriter, r *http.Request, share *model.ShareLink) (*model.File, bool) {
	result, err := h.tree.GetFileWithProject(r.Context(), share.ResourceID)
	if err != nil {
		InternalError(w, "failed to get file")
		return nil, false
	}
	if result == nil {
		NotFound(w, "file")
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

func (h *ShareHandler) serveSharedFile(w http.ResponseWriter, r *http.Request, share *model.ShareLink, result *repository.FileWithProject) {
	download, err := h.operations.Download(r.Context(), linkActor(r, share), result.Project, result.File, result.FolderPath)
	if err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return
	}
	serveDownload(w, r, result.File, download, linkDownload)
}

func (h *ShareHandler) downloadFolder(w http.ResponseWriter, r *http.Request, share *model.ShareLink, renderZIPError ZIPErrorRenderer) {
	targetFolder, ok := h.resolveSharedFolder(w, r, share)
	if !ok {
		return
	}

	project, ok := h.linkProject(w, r, share)
	if !ok {
		return
	}
	caller := "link:" + share.ID.String() + ":" + middleware.ClientIPFromContext(r.Context())
	if err := serveZIP(w, r, caller, func(ctx context.Context) (files.ZIP, error) {
		return h.operations.LinkZIP(ctx, linkActor(r, share), project, targetFolder)
	}); err != nil && !writeZIPErrorPage(w, r, err, renderZIPError, "/s/"+share.Token) {
		writeJSONFileError(w, err, "failed to list folder files")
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
	if err != nil {
		InternalError(w, "failed to get folder")
		return nil, false
	}
	if folder == nil {
		NotFound(w, "folder")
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
