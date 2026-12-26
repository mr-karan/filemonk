package handler

import (
	"encoding/json"
	"log/slog"
	"maps"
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

// ShareGrantHandler manages authenticated grants to users and groups.
type ShareGrantHandler struct {
	mail       *service.MailService
	shareRepo  *repository.ShareGrantRepository
	tree       *repository.TreeStore
	userRepo   *repository.UserRepository
	groupRepo  *repository.GroupRepository
	roles      *repository.AuthorizationRepository
	authorizer *authorization.Evaluator
}

func NewShareGrantHandler(
	shareRepo *repository.ShareGrantRepository,
	tree *repository.TreeStore,
	userRepo *repository.UserRepository,
	groupRepo *repository.GroupRepository,
	roles *repository.AuthorizationRepository,
	authorizer *authorization.Evaluator,
	mail *service.MailService,
) *ShareGrantHandler {
	return &ShareGrantHandler{
		mail:       mail,
		shareRepo:  shareRepo,
		tree:       tree,
		userRepo:   userRepo,
		groupRepo:  groupRepo,
		roles:      roles,
		authorizer: authorizer,
	}
}

type ShareGrantSubject struct {
	Type model.ShareSubjectType `json:"type"`
	ID   uuid.UUID              `json:"id"`
}

type CreateShareGrantRequest struct {
	ResourceType model.ResourceType  `json:"resource_type"`
	ResourceID   uuid.UUID           `json:"resource_id"`
	Role         model.Role          `json:"role"`
	RoleID       *uuid.UUID          `json:"role_id,omitempty"`
	Subjects     []ShareGrantSubject `json:"subjects"`
}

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

	metadata, err := h.tree.ResourceAuditMetadata(r.Context(), project.ID, req.ResourceType, req.ResourceID)
	if err != nil {
		InternalError(w, "failed to get resource")
		return
	}
	if metadata == nil {
		NotFound(w, "resource not found")
		return
	}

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

	recipientLabels := make(map[ShareGrantSubject]string)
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
			recipientLabels[ShareGrantSubject{Type: model.ShareSubjectUser, ID: id}] = users[id].Email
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
			recipientLabels[ShareGrantSubject{Type: model.ShareSubjectGroup, ID: id}] = groups[id].Name
		}
	}

	newIDs := make([]uuid.UUID, len(req.Subjects))
	grants := make([]*model.ShareGrant, 0, len(req.Subjects))
	for i, subject := range req.Subjects {
		newIDs[i] = repository.NewUUID()
		grants = append(grants, &model.ShareGrant{
			ID:           newIDs[i],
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
	}

	metadata["role"], metadata["role_id"] = role.Slug, role.ID
	facts := middleware.RequestFacts(r.Context())
	if err := h.shareRepo.CreateBatch(r.Context(), grants, func(grants []*model.ShareGrant) *model.AuditLog {
		recipients := make([]map[string]string, 0, len(grants))
		for _, grant := range grants {
			recipients = append(recipients, map[string]string{
				"type": string(grant.SubjectType), "id": grant.SubjectID.String(),
				"name":     recipientLabels[ShareGrantSubject{Type: grant.SubjectType, ID: grant.SubjectID}],
				"grant_id": grant.ID.String(),
			})
		}
		metadata["recipients"] = recipients
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareGrant,
			ResourceType: string(req.ResourceType),
			ResourceID:   req.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to create share grants")
		return
	}

	for i, grant := range grants {
		// An upsert keeps the old ID when it only changes an existing role.
		if grant.ID == newIDs[i] && grant.SubjectType == model.ShareSubjectUser && grant.SubjectID != user.ID {
			h.mail.SendShared(user.Name, grant.ID)
		}
	}

	Created(w, grants)
}

type ShareGrantSubjectResponse struct {
	Type  model.ShareSubjectType `json:"type"`
	User  *model.User            `json:"user,omitempty"`
	Group *model.Group           `json:"group,omitempty"`
}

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

	belongs, err := h.resourceBelongsToProject(r, project.ID, resourceType, resourceID)
	if err != nil {
		slog.ErrorContext(r.Context(), "failed to get resource for share grants", "error", err)
		InternalError(w, "failed to get resource")
		return
	}
	if !belongs {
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

	metadata := model.JSONB{
		"grant_id": grant.ID, "subject_type": grant.SubjectType, "subject_id": grant.SubjectID,
		"role": grant.Role, "role_id": grant.RoleID,
	}
	switch grant.SubjectType {
	case model.ShareSubjectUser:
		subject, err := h.userRepo.GetByID(r.Context(), grant.SubjectID)
		if err != nil {
			slog.WarnContext(r.Context(), "failed to get revoked grant recipient", "error", err)
		}
		if subject != nil {
			metadata["recipients"] = subject.Email
		}
	case model.ShareSubjectGroup:
		subject, err := h.groupRepo.GetByID(r.Context(), grant.SubjectID)
		if err != nil {
			slog.WarnContext(r.Context(), "failed to get revoked grant recipient", "error", err)
		}
		if subject != nil {
			metadata["recipients"] = subject.Name
		}
	}
	resource, err := h.tree.ResourceAuditMetadata(r.Context(), project.ID, grant.ResourceType, grant.ResourceID)
	if err != nil {
		slog.WarnContext(r.Context(), "failed to get revoked grant resource", "error", err)
	}
	maps.Copy(metadata, resource)

	facts := middleware.RequestFacts(r.Context())
	if err := h.shareRepo.Delete(r.Context(), id, func(uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &user.ID,
			Action:       model.AuditShareRevoke,
			ResourceType: string(grant.ResourceType),
			ResourceID:   grant.ResourceID,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to delete share grant")
		return
	}

	NoContent(w)
}

func (h *ShareGrantHandler) resourceBelongsToProject(r *http.Request, projectID uuid.UUID, resourceType model.ResourceType, resourceID uuid.UUID) (bool, error) {
	switch resourceType {
	case model.ResourceTypeFile:
		file, err := h.tree.GetFile(r.Context(), resourceID)
		if err != nil || file == nil {
			return false, err
		}
		folder, err := h.tree.GetFolder(r.Context(), file.FolderID)
		if err != nil || folder == nil {
			return false, err
		}
		return folder.ProjectID == projectID, nil
	case model.ResourceTypeFolder:
		folder, err := h.tree.GetFolder(r.Context(), resourceID)
		if err != nil || folder == nil {
			return false, err
		}
		return folder.ProjectID == projectID, nil
	default:
		return false, nil
	}
}
