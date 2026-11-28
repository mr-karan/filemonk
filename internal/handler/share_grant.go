package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// ShareGrantHandler handles share grant endpoints
// Share grants are user/group-based and authenticated.
type ShareGrantHandler struct {
	shareRepo    *repository.ShareGrantRepository
	tree         *repository.TreeStore
	userRepo     *repository.UserRepository
	groupRepo    *repository.GroupRepository
	auditService *service.AuditService
	roles        *repository.AuthorizationRepository
	authorizer   *authorization.Evaluator
}

// NewShareGrantHandler creates a new ShareGrantHandler
func NewShareGrantHandler(
	shareRepo *repository.ShareGrantRepository,
	tree *repository.TreeStore,
	userRepo *repository.UserRepository,
	groupRepo *repository.GroupRepository,
	auditService *service.AuditService,
	roles *repository.AuthorizationRepository,
	authorizer *authorization.Evaluator,
) *ShareGrantHandler {
	return &ShareGrantHandler{
		shareRepo:    shareRepo,
		tree:         tree,
		userRepo:     userRepo,
		groupRepo:    groupRepo,
		auditService: auditService,
		roles:        roles,
		authorizer:   authorizer,
	}
}

// ShareGrantSubject represents a share subject in requests
type ShareGrantSubject struct {
	Type model.ShareSubjectType `json:"type"`
	ID   uuid.UUID              `json:"id"`
}

// CreateShareGrantRequest represents a request to create share grants
type CreateShareGrantRequest struct {
	ResourceType model.ResourceType  `json:"resource_type"`
	ResourceID   uuid.UUID           `json:"resource_id"`
	Role         model.Role          `json:"role"`
	RoleID       *uuid.UUID          `json:"role_id,omitempty"`
	Subjects     []ShareGrantSubject `json:"subjects"`
}

// Create creates share grants for a resource
func (h *ShareGrantHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	var req CreateShareGrantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if !req.ResourceType.IsValid() || req.ResourceID == uuid.Nil {
		BadRequest(w, "invalid resource")
		return
	}

	role, err := resolveRoleSelection(r.Context(), h.roles, authorization.ScopeShare, req.RoleID, req.Role, "viewer")
	if err != nil {
		BadRequest(w, "invalid role")
		return
	}
	allowed, err := h.authorizer.CanAssignRole(r.Context(), authorization.PrincipalFromUser(user), project.ID, role.Permissions)
	if err != nil {
		InternalError(w, "failed to validate role assignment")
		return
	}
	if !allowed {
		Forbidden(w, "cannot grant permissions you do not have")
		return
	}

	if len(req.Subjects) == 0 {
		BadRequest(w, "subjects are required")
		return
	}

	if !h.resourceBelongsToProject(r, project.ID, req.ResourceType, req.ResourceID) {
		NotFound(w, "resource not found")
		return
	}

	// Pre-validate all subjects before creating any grants
	userIDs := make([]uuid.UUID, 0)
	groupIDs := make([]uuid.UUID, 0)
	for _, subject := range req.Subjects {
		if !subject.Type.IsValid() || subject.ID == uuid.Nil {
			BadRequest(w, "invalid subject")
			return
		}
		switch subject.Type {
		case model.ShareSubjectUser:
			userIDs = append(userIDs, subject.ID)
		case model.ShareSubjectGroup:
			groupIDs = append(groupIDs, subject.ID)
		}
	}

	if len(userIDs) > 0 {
		users, err := h.userRepo.GetByIDs(r.Context(), userIDs)
		if err != nil {
			InternalError(w, "failed to validate users")
			return
		}
		for _, id := range userIDs {
			if users[id] == nil {
				NotFound(w, "user not found: "+id.String())
				return
			}
		}
	}

	if len(groupIDs) > 0 {
		groups, err := h.groupRepo.GetByIDs(r.Context(), groupIDs)
		if err != nil {
			InternalError(w, "failed to validate groups")
			return
		}
		for _, id := range groupIDs {
			if groups[id] == nil {
				NotFound(w, "group not found: "+id.String())
				return
			}
		}
	}

	// Build grants for atomic batch insert
	grants := make([]*model.ShareGrant, 0, len(req.Subjects))
	subjectMeta := make([]map[string]string, 0, len(req.Subjects))
	for _, subject := range req.Subjects {
		grants = append(grants, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: req.ResourceType,
			ResourceID:   req.ResourceID,
			SubjectType:  subject.Type,
			SubjectID:    subject.ID,
			RoleID:       role.ID,
			Role:         model.Role(role.Slug),
			RoleName:     role.DisplayName,
			CreatedBy:    user.ID,
		})
		subjectMeta = append(subjectMeta, map[string]string{
			"type": string(subject.Type),
			"id":   subject.ID.String(),
		})
	}

	if err := h.shareRepo.CreateBatch(r.Context(), grants); err != nil {
		InternalError(w, "failed to create share grants")
		return
	}

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		Action:       model.AuditShareGrant,
		ResourceType: string(req.ResourceType),
		ResourceID:   req.ResourceID,
		ProjectID:    project.ID,
		Metadata: model.JSONB{
			"role":     role.Slug,
			"role_id":  role.ID.String(),
			"subjects": subjectMeta,
		},
	})

	Created(w, grants)
}

// ShareGrantSubjectResponse represents subject info in responses
type ShareGrantSubjectResponse struct {
	Type  model.ShareSubjectType `json:"type"`
	User  *model.User            `json:"user,omitempty"`
	Group *model.Group           `json:"group,omitempty"`
}

// ShareGrantResponse represents a share grant response
type ShareGrantResponse struct {
	ID           uuid.UUID                 `json:"id"`
	ResourceType model.ResourceType        `json:"resource_type"`
	ResourceID   uuid.UUID                 `json:"resource_id"`
	RoleID       uuid.UUID                 `json:"role_id"`
	Role         model.Role                `json:"role"`
	RoleName     string                    `json:"role_name,omitempty"`
	Subject      ShareGrantSubjectResponse `json:"subject"`
	CreatedAt    time.Time                 `json:"created_at"`
}

// List lists share grants for a resource
func (h *ShareGrantHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	resourceType := model.ResourceType(r.URL.Query().Get("resource_type"))
	resourceIDStr := r.URL.Query().Get("resource_id")
	resourceID, err := uuid.Parse(resourceIDStr)
	if err != nil || !resourceType.IsValid() {
		BadRequest(w, "resource_type and resource_id are required")
		return
	}

	if !h.resourceBelongsToProject(r, project.ID, resourceType, resourceID) {
		NotFound(w, "resource not found")
		return
	}

	grants, err := h.shareRepo.ListByResource(r.Context(), resourceType, resourceID)
	if err != nil {
		InternalError(w, "failed to list share grants")
		return
	}

	userIDSet := make(map[uuid.UUID]struct{})
	groupIDSet := make(map[uuid.UUID]struct{})
	for _, grant := range grants {
		switch grant.SubjectType {
		case model.ShareSubjectUser:
			userIDSet[grant.SubjectID] = struct{}{}
		case model.ShareSubjectGroup:
			groupIDSet[grant.SubjectID] = struct{}{}
		}
	}

	userIDs := make([]uuid.UUID, 0, len(userIDSet))
	for id := range userIDSet {
		userIDs = append(userIDs, id)
	}
	groupIDs := make([]uuid.UUID, 0, len(groupIDSet))
	for id := range groupIDSet {
		groupIDs = append(groupIDs, id)
	}

	users, err := h.userRepo.GetByIDs(r.Context(), userIDs)
	if err != nil {
		InternalError(w, "failed to load share users")
		return
	}

	groups, err := h.groupRepo.GetByIDs(r.Context(), groupIDs)
	if err != nil {
		InternalError(w, "failed to load share groups")
		return
	}

	responses := make([]*ShareGrantResponse, 0, len(grants))
	for _, grant := range grants {
		resp := &ShareGrantResponse{
			ID:           grant.ID,
			ResourceType: grant.ResourceType,
			ResourceID:   grant.ResourceID,
			RoleID:       grant.RoleID,
			Role:         grant.Role,
			RoleName:     grant.RoleName,
			CreatedAt:    grant.CreatedAt,
			Subject:      ShareGrantSubjectResponse{Type: grant.SubjectType},
		}

		switch grant.SubjectType {
		case model.ShareSubjectUser:
			if user := users[grant.SubjectID]; user != nil {
				resp.Subject.User = user
			} else {
				continue
			}
		case model.ShareSubjectGroup:
			if group := groups[grant.SubjectID]; group != nil {
				resp.Subject.Group = group
			} else {
				continue
			}
		}

		responses = append(responses, resp)
	}

	Success(w, responses)
}

// Delete deletes a share grant
func (h *ShareGrantHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid share grant ID")
		return
	}

	grant, err := h.shareRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get share grant")
		return
	}
	if grant == nil || grant.ProjectID != project.ID {
		NotFound(w, "share grant not found")
		return
	}

	if err := h.shareRepo.Delete(r.Context(), id); err != nil {
		InternalError(w, "failed to delete share grant")
		return
	}

	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		Action:       model.AuditShareRevoke,
		ResourceType: string(grant.ResourceType),
		ResourceID:   grant.ResourceID,
		ProjectID:    project.ID,
		Metadata: model.JSONB{
			"subject_type": grant.SubjectType,
			"subject_id":   grant.SubjectID.String(),
		},
	})

	NoContent(w)
}

func (h *ShareGrantHandler) resourceBelongsToProject(r *http.Request, projectID uuid.UUID, resourceType model.ResourceType, resourceID uuid.UUID) bool {
	switch resourceType {
	case model.ResourceTypeFile:
		file, err := h.tree.GetFile(r.Context(), resourceID)
		if err != nil || file == nil {
			return false
		}
		folder, err := h.tree.GetFolder(r.Context(), file.FolderID)
		if err != nil || folder == nil {
			return false
		}
		return folder.ProjectID == projectID
	case model.ResourceTypeFolder:
		folder, err := h.tree.GetFolder(r.Context(), resourceID)
		if err != nil || folder == nil {
			return false
		}
		return folder.ProjectID == projectID
	default:
		return false
	}
}
