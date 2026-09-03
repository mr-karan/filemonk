package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

// ProjectHandler handles project endpoints
type ProjectHandler struct {
	projectRepo  *repository.ProjectRepository
	memberRepo   *repository.MemberRepository
	folderRepo   *repository.FolderRepository
	userRepo     *repository.UserRepository
	groupRepo    *repository.GroupRepository
	auditService *service.AuditService
	// storage is consulted only to refuse a backend that is not set up. A
	// project naming an unconfigured backend is not a harmless typo: its files
	// end up on whatever the default is, while the record says otherwise.
	storage *storage.Manager
	// deletions retires the objects a deleted project leaves behind.
	deletions *repository.ObjectDeletionRepository
	logger    *slog.Logger
}

// NewProjectHandler creates a new ProjectHandler
func NewProjectHandler(
	projectRepo *repository.ProjectRepository,
	memberRepo *repository.MemberRepository,
	folderRepo *repository.FolderRepository,
	userRepo *repository.UserRepository,
	groupRepo *repository.GroupRepository,
	auditService *service.AuditService,
	storageManager *storage.Manager,
	deletions *repository.ObjectDeletionRepository,
	logger *slog.Logger,
) *ProjectHandler {
	return &ProjectHandler{
		projectRepo:  projectRepo,
		memberRepo:   memberRepo,
		folderRepo:   folderRepo,
		userRepo:     userRepo,
		groupRepo:    groupRepo,
		auditService: auditService,
		storage:      storageManager,
		deletions:    deletions,
		logger:       logger.With("component", "project_handler"),
	}
}

// ProjectWithStats represents a project with additional statistics
type ProjectWithStats struct {
	*model.Project
	FileCount   int    `json:"file_count"`
	StorageUsed int64  `json:"storage_used"`
	OwnerName   string `json:"owner_name,omitempty"`
	OwnerEmail  string `json:"owner_email,omitempty"`
}

// List lists projects for the current user
func (h *ProjectHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	projects, total, err := middleware.ListAccessibleProjects(r.Context(), h.projectRepo, user, limit, offset)
	if err != nil {
		InternalError(w, "failed to list projects")
		return
	}

	projectIDs := make([]uuid.UUID, len(projects))
	for i, p := range projects {
		projectIDs[i] = p.ID
	}

	stats, err := h.projectRepo.GetProjectsStats(r.Context(), projectIDs)
	if err != nil {
		InternalError(w, "failed to get project stats")
		return
	}

	ownerIDs := make([]uuid.UUID, 0, len(projects))
	seenOwnerIDs := make(map[uuid.UUID]struct{}, len(projects))
	for _, p := range projects {
		if _, seen := seenOwnerIDs[p.OwnerID]; seen {
			continue
		}
		seenOwnerIDs[p.OwnerID] = struct{}{}
		ownerIDs = append(ownerIDs, p.OwnerID)
	}
	owners, err := h.userRepo.GetByIDs(r.Context(), ownerIDs)
	if err != nil {
		InternalError(w, "failed to load project owners")
		return
	}

	result := make([]*ProjectWithStats, 0, len(projects))
	for _, p := range projects {
		s := stats[p.ID]
		item := &ProjectWithStats{
			Project:     p,
			FileCount:   s.FileCount,
			StorageUsed: s.StorageUsed,
		}
		if owner := owners[p.OwnerID]; owner != nil {
			item.OwnerName = owner.Name
			item.OwnerEmail = owner.Email
		}
		result = append(result, item)
	}

	Paginated(w, result, total, limit, offset)
}

// CreateProjectRequest represents a request to create a project
type CreateProjectRequest struct {
	Name              string               `json:"name"`
	Slug              string               `json:"slug,omitempty"`
	Description       string               `json:"description,omitempty"`
	StorageBackend    model.StorageBackend `json:"storage_backend,omitempty"`
	StorageQuotaBytes *int64               `json:"storage_quota_bytes,omitempty"`
}

// Create creates a new project
func (h *ProjectHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	var req CreateProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	// Generate slug if not provided
	if req.Slug == "" {
		req.Slug = generateSlug(req.Name)
	}

	// Validate slug
	if !isValidSlug(req.Slug) {
		BadRequest(w, "invalid slug format")
		return
	}

	// Check if slug is taken
	existing, err := h.projectRepo.GetBySlug(r.Context(), req.Slug)
	if err != nil {
		InternalError(w, "failed to check existing project")
		return
	}
	if existing != nil {
		Conflict(w, "project with this slug already exists")
		return
	}

	// Storage is an instance-level choice. A caller may repeat the configured
	// backend for compatibility with older clients, but may not override it for
	// one project: a per-project selector is how an S3 deployment quietly put
	// CPG data on one node's local disk.
	configuredBackend := h.storage.DefaultBackendName()
	if req.StorageBackend != "" && req.StorageBackend != configuredBackend {
		BadRequest(w, fmt.Sprintf(
			"storage backend is configured globally as %q and cannot be overridden per project",
			configuredBackend))
		return
	}
	req.StorageBackend = configuredBackend

	if !req.StorageBackend.IsValid() {
		BadRequest(w, "invalid globally configured storage backend")
		return
	}

	// A backend name being valid is not the same as it being usable. "s3" is
	// always a valid name and is only a destination if a bucket was
	// configured; accepting it otherwise wrote the project's files to local
	// disk while the project claimed S3, and the first sign of it was a
	// download failing much later.
	if !h.storage.IsConfigured(req.StorageBackend) {
		BadRequest(w, fmt.Sprintf(
			"storage backend %q is not configured on this server; available: %s",
			req.StorageBackend, strings.Join(h.storage.Configured(), ", ")))
		return
	}

	if !validPositiveLimit(req.StorageQuotaBytes) {
		BadRequest(w, "storage quota must be greater than zero; omit it to leave the project without one")
		return
	}

	var description *string
	if req.Description != "" {
		description = &req.Description
	}

	project := &model.Project{
		Name: req.Name,
		Slug: req.Slug,
		Description: func() string {
			if description == nil {
				return ""
			}
			return *description
		}(),
		OwnerID:           user.ID,
		StorageBackend:    req.StorageBackend,
		StorageQuotaBytes: req.StorageQuotaBytes,
		// User deletion keeps this UUID pointing at the deleted account row so
		// historical ownership remains attributed.
		CreatedByUserID: &user.ID,
	}

	if err := h.projectRepo.Create(r.Context(), project); err != nil {
		if errors.Is(err, repository.ErrProjectSlugExists) {
			Conflict(w, "project with this slug already exists")
			return
		}
		InternalError(w, "failed to create project")
		return
	}

	if err := h.memberRepo.Add(r.Context(), &model.ProjectMember{
		ProjectID: project.ID,
		UserID:    user.ID,
		Role:      model.RoleAdmin,
	}); err != nil {
		InternalError(w, "failed to create project membership")
		return
	}

	// Create root folder for the project
	_, err = h.folderRepo.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to create root folder")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "project.create",
		ResourceType: "project",
		ResourceID:   project.ID,
		ProjectID:    project.ID,
		ProjectLabel: project.Name,
		Metadata:     model.JSONB{"name": project.Name, "slug": project.Slug},
	})

	Created(w, project)
}

// Get returns a project by slug
func (h *ProjectHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	fileCount, _ := h.projectRepo.GetFileCount(r.Context(), project.ID)
	storageUsed, _ := h.projectRepo.GetStorageUsed(r.Context(), project.ID)

	result := &ProjectWithStats{
		Project:     project,
		FileCount:   fileCount,
		StorageUsed: storageUsed,
	}

	Success(w, result)
}

// UpdateProjectRequest represents a request to update a project
type UpdateProjectRequest struct {
	Name              *string               `json:"name,omitempty"`
	Description       *string               `json:"description,omitempty"`
	StorageBackend    *model.StorageBackend `json:"storage_backend,omitempty"`
	StorageQuotaBytes *int64                `json:"storage_quota_bytes,omitempty"`
	// OwnerGroupID transfers the project to another team. Sent as the empty
	// UUID to leave it with no team at all.
	OwnerGroupID *uuid.UUID `json:"owner_group_id,omitempty"`
}

// Update updates a project
func (h *ProjectHandler) Update(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	var req UpdateProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.StorageBackend != nil {
		BadRequest(w, "storage backend is configured globally and cannot be changed per project")
		return
	}

	// The quota and the owning team are instance-admin only, not project-admin.
	//
	// A team's quota is meant to bind the projects under it, and both of these
	// are ways out of it: raise the project's own override, or move the project
	// to a team that has no quota. Letting a project admin do either makes the
	// limit escapable by exactly the people it exists to constrain, which is
	// the same reasoning that made limits resolve most-restrictive rather than
	// most-permissive.
	if req.StorageQuotaBytes != nil || req.OwnerGroupID != nil {
		if user == nil || !user.IsAdmin {
			Forbidden(w, "instance administrator access is required to change a project's quota or owning team")
			return
		}
	}

	if req.Name != nil {
		project.Name = *req.Name
	}
	if req.Description != nil {
		project.Description = *req.Description
	}
	if req.StorageQuotaBytes != nil {
		if !validPositiveLimit(req.StorageQuotaBytes) {
			BadRequest(w, "storage quota must be greater than zero; omit it to leave the project without one")
			return
		}
		project.StorageQuotaBytes = req.StorageQuotaBytes
	}
	if req.OwnerGroupID != nil {
		// The zero UUID is how a caller says "no team": JSON null is
		// indistinguishable from the field being absent, and leaving a project
		// with the wrong owner because the request could not express "none"
		// would be worse than a slightly odd sentinel.
		if *req.OwnerGroupID == uuid.Nil {
			project.OwnerGroupID = nil
		} else {
			group, err := h.groupRepo.GetByID(r.Context(), *req.OwnerGroupID)
			if err != nil {
				InternalError(w, "failed to get team")
				return
			}
			if group == nil {
				BadRequest(w, "unknown team")
				return
			}
			project.OwnerGroupID = req.OwnerGroupID
		}
	}

	if err := h.projectRepo.Update(r.Context(), project); err != nil {
		InternalError(w, "failed to update project")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "project.update",
		ResourceType: "project",
		ResourceID:   project.ID,
		ProjectID:    project.ID,
	})

	Success(w, project)
}

// Delete deletes a project
func (h *ProjectHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	// Queued before deletion, but the audit service writes asynchronously,
	// so the row may land after the project is gone. The labels keep the
	// record meaningful once the references are cleared.
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       "project.delete",
		ResourceType: "project",
		ResourceID:   project.ID,
		ProjectID:    project.ID,
		ProjectLabel: project.Name,
		Metadata:     model.JSONB{"name": project.Name, "slug": project.Slug},
	})

	backend := h.storage.GetBackendForProject(project)
	abortMultipart := func(_ context.Context, key, uploadID string) error {
		multipartBackend, ok := backend.(storage.MultipartBackend)
		if !ok {
			return fmt.Errorf("storage backend does not support multipart uploads")
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return multipartBackend.AbortMultipartUpload(cleanupCtx, key, uploadID)
	}

	if err := h.projectRepo.DeleteWithCleanup(r.Context(), project.ID, h.deletions, abortMultipart); err != nil {
		if errors.Is(err, repository.ErrProjectNotFound) {
			NotFound(w, "project not found")
			return
		}
		InternalError(w, "failed to delete project")
		return
	}

	NoContent(w)
}

// generateSlug generates a URL-safe slug from a name
func generateSlug(name string) string {
	// Convert to lowercase
	slug := strings.ToLower(name)

	// Replace spaces and underscores with hyphens
	slug = strings.ReplaceAll(slug, " ", "-")
	slug = strings.ReplaceAll(slug, "_", "-")

	// Remove non-alphanumeric characters except hyphens
	re := regexp.MustCompile(`[^a-z0-9-]`)
	slug = re.ReplaceAllString(slug, "")

	// Remove consecutive hyphens
	re = regexp.MustCompile(`-+`)
	slug = re.ReplaceAllString(slug, "-")

	// Trim hyphens from start and end
	slug = strings.Trim(slug, "-")

	return slug
}

// isValidSlug checks if a slug is valid
func isValidSlug(slug string) bool {
	if len(slug) < 1 || len(slug) > 100 {
		return false
	}
	re := regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)
	return re.MatchString(slug)
}

// validPositiveLimit reports whether a limit a caller supplied is usable.
//
// A nil pointer is fine: it means "no limit set here", which is the tier
// declining to decide. A zero or negative value is not a stricter limit, it is
// an outage — nothing could be uploaded and the reason would be invisible on
// every page that shows the quota as a number. Anyone meaning "unlimited" omits
// the field.
//
// The same rule was already enforced on a team's limits and not on a project's,
// which is the same field with the same meaning one tier down.
func validPositiveLimit(v *int64) bool {
	return v == nil || *v > 0
}
