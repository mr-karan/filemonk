package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

type ProjectHandler struct {
	projectRepo *repository.ProjectRepository
	userRepo    *repository.UserRepository
	groupRepo   *repository.GroupRepository
	limits      *service.LimitsService
	storage     *storage.Manager
}

func NewProjectHandler(
	projectRepo *repository.ProjectRepository,
	userRepo *repository.UserRepository,
	groupRepo *repository.GroupRepository,
	storageManager *storage.Manager,
	limits *service.LimitsService,
) *ProjectHandler {
	return &ProjectHandler{
		projectRepo: projectRepo,
		userRepo:    userRepo,
		groupRepo:   groupRepo,
		storage:     storageManager,
		limits:      limits,
	}
}

type ProjectWithStats struct {
	*model.Project
	FileCount   int    `json:"file_count"`
	StorageUsed int64  `json:"storage_used"`
	OwnerName   string `json:"owner_name,omitempty"`
	OwnerEmail  string `json:"owner_email,omitempty"`
}

func (h *ProjectHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	projects, total, err := authorization.ListAccessibleProjects(r.Context(), h.projectRepo, authorization.PrincipalFromUser(user), limit, offset)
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

	List(w, result, &Page{Total: total, Limit: limit, Offset: offset})
}

type CreateProjectRequest struct {
	Name              string               `json:"name"`
	Slug              string               `json:"slug,omitempty"`
	Description       string               `json:"description,omitempty"`
	StorageBackend    model.StorageBackend `json:"storage_backend,omitempty"`
	StorageQuotaBytes *int64               `json:"storage_quota_bytes,omitempty"`
	DefaultTTLDays    *int                 `json:"default_ttl_days,omitempty"`
}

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

	if !requireName(w, &req.Name) {
		return
	}

	if req.Slug == "" {
		req.Slug = generateSlug(req.Name)
	}

	if !isValidSlug(req.Slug) {
		BadRequest(w, "invalid slug format")
		return
	}

	existing, err := h.projectRepo.GetBySlug(r.Context(), req.Slug)
	if err != nil {
		InternalError(w, "failed to check existing project")
		return
	}
	if existing != nil {
		Conflict(w, "project with this slug already exists")
		return
	}

	// Older clients may repeat the instance's storage backend in the request. A
	// per-project override can strand S3 deployment data on one node's disk.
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

	// An unconfigured backend can silently fall back to local storage while the
	// project still advertises the requested backend.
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

	if !h.validProjectLifetime(w, req.DefaultTTLDays) {
		return
	}
	if req.StorageQuotaBytes != nil && !user.IsAdmin {
		Forbidden(w, "instance administrator access is required to set a project's quota")
		return
	}

	project := &model.Project{
		Name:              req.Name,
		Slug:              req.Slug,
		Description:       req.Description,
		OwnerID:           user.ID,
		StorageBackend:    req.StorageBackend,
		StorageQuotaBytes: req.StorageQuotaBytes,
		DefaultTTLDays:    req.DefaultTTLDays,
		// User deletion keeps this UUID pointing at the deleted account row so
		// historical ownership remains attributed.
		CreatedByUserID: &user.ID,
	}

	facts := middleware.RequestFacts(r.Context())
	if err := h.projectRepo.CreateWithOwnerSetup(r.Context(), project, func(project *model.Project) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditProjectCreate,
			ResourceType: "project",
			ResourceID:   project.ID,
			ProjectID:    project.ID,
			ProjectLabel: project.Name,
			Metadata:     model.JSONB{"name": project.Name, "slug": project.Slug},
		})
	}); err != nil {
		if errors.Is(err, repository.ErrProjectSlugExists) {
			Conflict(w, "project with this slug already exists")
			return
		}
		InternalError(w, "failed to create project")
		return
	}

	Created(w, project)
}

func (h *ProjectHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	stats, err := h.projectRepo.GetStats(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to get project statistics")
		return
	}

	result := &ProjectWithStats{
		Project:     project,
		FileCount:   stats.FileCount,
		StorageUsed: stats.StorageUsed,
	}

	Success(w, result)
}

type UpdateProjectRequest struct {
	Name              *string               `json:"name,omitempty"`
	Description       *string               `json:"description,omitempty"`
	StorageBackend    *model.StorageBackend `json:"storage_backend,omitempty"`
	StorageQuotaBytes *int64                `json:"storage_quota_bytes,omitempty"`
	DefaultTTLDays    nullableLimit[int]    `json:"default_ttl_days"`
	// OwnerGroupID transfers the project to another team. Sent as the empty
	// UUID to leave it with no team at all.
	OwnerGroupID *uuid.UUID `json:"owner_group_id,omitempty"`
}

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

	// The quota and owning team are instance-admin only. Otherwise a project
	// administrator could escape the team quota by raising an override or
	// moving the project.
	if req.StorageQuotaBytes != nil || req.OwnerGroupID != nil {
		if user == nil || !user.IsAdmin {
			Forbidden(w, "instance administrator access is required to change a project's quota or owning team")
			return
		}
	}

	if req.DefaultTTLDays.provided {
		if project.PersonalOwnerID != nil {
			Forbidden(w, "personal workspace lifetime is configured by the instance administrator")
			return
		}
		if !h.validProjectLifetime(w, req.DefaultTTLDays.value) {
			return
		}
	}

	if req.Name != nil && *req.Name != project.Name {
		if !requireName(w, req.Name) {
			return
		}
	}
	if !validPositiveLimit(req.StorageQuotaBytes) {
		BadRequest(w, "storage quota must be greater than zero; omit it to leave the project without one")
		return
	}
	var ownerGroupID *uuid.UUID
	if req.OwnerGroupID != nil {
		// The zero UUID is how a caller says "no team": JSON null is
		// indistinguishable from the field being absent, and leaving a project
		// with the wrong owner because the request could not express "none"
		// would be worse than a slightly odd sentinel.
		if *req.OwnerGroupID != uuid.Nil {
			group, err := h.groupRepo.GetByID(r.Context(), *req.OwnerGroupID)
			if err != nil {
				InternalError(w, "failed to get team")
				return
			}
			if group == nil {
				BadRequest(w, "unknown team")
				return
			}
			ownerGroupID = req.OwnerGroupID
		}
	}

	facts := middleware.RequestFacts(r.Context())
	project, err := h.projectRepo.UpdateSettings(r.Context(), project.ID, repository.ProjectChanges{
		Name: req.Name, Description: req.Description,
		SetStorageQuota: req.StorageQuotaBytes != nil, StorageQuotaBytes: req.StorageQuotaBytes,
		SetOwnerGroup: req.OwnerGroupID != nil, OwnerGroupID: ownerGroupID,
		SetDefaultTTL: req.DefaultTTLDays.provided, DefaultTTLDays: req.DefaultTTLDays.value,
	}, func(update repository.ProjectUpdate) *model.AuditLog {
		project := update.Project
		metadata := model.JSONB{"name": project.Name, "slug": project.Slug}
		if update.OldTeam != nil || update.NewTeam != nil {
			metadata["old_team"], metadata["old_team_id"] = teamNameAndID(update.OldTeam)
			metadata["new_team"], metadata["new_team_id"] = teamNameAndID(update.NewTeam)
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditProjectUpdate,
			ResourceType: "project",
			ResourceID:   project.ID,
			ProjectID:    project.ID,
			ProjectLabel: project.Name,
			Metadata:     metadata,
		})
	})
	if err != nil {
		InternalError(w, "failed to update project")
		return
	}

	Success(w, project)
}

// teamNameAndID returns nil for both when there is no team.
func teamNameAndID(team *model.Group) (name, id any) {
	if team == nil {
		return nil, nil
	}
	return team.Name, team.ID
}

func (h *ProjectHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	facts := middleware.RequestFacts(r.Context())
	if err := h.projectRepo.DeleteWithCleanup(r.Context(), project.ID, func(id uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			ActorLabel:   user.Email,
			Action:       model.AuditProjectDelete,
			ResourceType: "project",
			ResourceID:   id,
			ProjectID:    id,
			ProjectLabel: project.Name,
			Metadata:     model.JSONB{"name": project.Name, "slug": project.Slug},
		})
	}); err != nil {
		if errors.Is(err, repository.ErrProjectNotFound) {
			NotFound(w, "project not found")
			return
		}
		InternalError(w, "failed to delete project")
		return
	}

	NoContent(w)
}

var (
	slugInvalidChars       = regexp.MustCompile(`[^a-z0-9-]`)
	slugConsecutiveHyphens = regexp.MustCompile(`-+`)
	validSlugPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)
)

func generateSlug(name string) string {
	slug := strings.ToLower(name)

	slug = strings.ReplaceAll(slug, " ", "-")
	slug = strings.ReplaceAll(slug, "_", "-")

	slug = slugInvalidChars.ReplaceAllString(slug, "")

	slug = slugConsecutiveHyphens.ReplaceAllString(slug, "-")

	slug = strings.Trim(slug, "-")

	return slug
}

func isValidSlug(slug string) bool {
	if len(slug) < 1 || len(slug) > 100 {
		return false
	}
	return validSlugPattern.MatchString(slug)
}

// A nil pointer is fine: it means "no limit set here", which is the tier
// declining to decide. A zero or negative value is not a stricter limit, it is
// an outage — nothing could be uploaded and the reason would be invisible on
// every page that shows the quota as a number. Anyone meaning "unlimited" omits
// the field.
func (h *ProjectHandler) validProjectLifetime(w http.ResponseWriter, days *int) bool {
	if err := h.limits.ValidateTTLDays(days); err != nil {
		BadRequest(w, err.Error())
		return false
	}
	if days != nil && *days <= 0 {
		BadRequest(w, "default file lifetime must be greater than zero")
		return false
	}
	return true
}

// requireName trims name in place, so spaces alone do not count as a name.
// An update calls it only for a changed name: older versions stored blank ones,
// and a form that sends one back must still save.
func requireName(w http.ResponseWriter, name *string) bool {
	*name = strings.TrimSpace(*name)
	if *name == "" {
		BadRequest(w, "name is required")
		return false
	}
	return true
}

func validPositiveLimit(v *int64) bool {
	return v == nil || *v > 0
}
