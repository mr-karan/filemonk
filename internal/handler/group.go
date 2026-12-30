package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// GroupHandler manages instance-wide teams on behalf of system administrators.
type GroupHandler struct {
	groupRepo   *repository.GroupRepository
	userRepo    *repository.UserRepository
	teamRepo    *repository.TeamRepository
	projectRepo *repository.ProjectRepository
	roles       *repository.AuthorizationRepository
	limits      *service.LimitsService
}

func NewGroupHandler(
	groupRepo *repository.GroupRepository,
	userRepo *repository.UserRepository,
	teamRepo *repository.TeamRepository,
	projectRepo *repository.ProjectRepository,
	roles *repository.AuthorizationRepository,
	limits *service.LimitsService,
) *GroupHandler {
	return &GroupHandler{
		groupRepo:   groupRepo,
		userRepo:    userRepo,
		teamRepo:    teamRepo,
		projectRepo: projectRepo,
		roles:       roles,
		limits:      limits,
	}
}

func (h *GroupHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}
	search := r.URL.Query().Get("query")

	groups, total, err := h.groupRepo.List(r.Context(), search, limit, offset)
	if err != nil {
		InternalError(w, "failed to list groups")
		return
	}

	List(w, groups, &Page{Total: total, Limit: limit, Offset: offset})
}

func (h *GroupHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	group, err := h.groupRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get group")
		return
	}
	if group == nil {
		NotFound(w, "group not found")
		return
	}

	Success(w, group)
}

type CreateGroupRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

func (h *GroupHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	var req CreateGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if !requireName(w, &req.Name) {
		return
	}

	group := &model.Group{
		Name: req.Name,
		Description: func() string {
			if req.Description == nil {
				return ""
			}
			return *req.Description
		}(),
		CreatedBy: user.ID,
	}

	if err := h.groupRepo.Create(r.Context(), group, func(group *model.Group) *model.AuditLog {
		return teamAuditLog(r, service.AuditEntry{
			Action:       model.AuditTeamCreate,
			ResourceType: "team",
			ResourceID:   group.ID,
			Metadata:     model.JSONB{"name": group.Name, "description": group.Description},
		})
	}); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "group with this name already exists")
			return
		}
		InternalError(w, "failed to create group")
		return
	}

	Created(w, group)
}

type UpdateGroupRequest struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (h *GroupHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	var req UpdateGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	group, err := h.groupRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get group")
		return
	}
	if group == nil {
		NotFound(w, "group not found")
		return
	}

	if req.Name != nil && *req.Name != group.Name {
		if !requireName(w, req.Name) {
			return
		}
	}

	group, err = h.groupRepo.Update(r.Context(), id, repository.GroupChanges{Name: req.Name, Description: req.Description}, teamUpdateEvent(r))
	if err != nil {
		if errors.Is(err, repository.ErrGroupNotFound) {
			NotFound(w, "group not found")
			return
		}
		if isDuplicateError(err) {
			Conflict(w, "group with this name already exists")
			return
		}
		InternalError(w, "failed to update group")
		return
	}

	Success(w, group)
}

func (h *GroupHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	err = h.groupRepo.Delete(r.Context(), id, teamShareEvent(r), func(deleted repository.GroupDeletion) *model.AuditLog {
		return teamAuditLog(r, service.AuditEntry{
			Action:       model.AuditTeamDelete,
			ResourceType: "team",
			ResourceID:   deleted.Group.ID,
			Metadata:     model.JSONB{"name": deleted.Group.Name, "project_roles": deleted.ProjectRoles},
		})
	})
	if err != nil && !errors.Is(err, repository.ErrGroupNotFound) {
		if errors.Is(err, repository.ErrGroupOwnsProjects) {
			Conflict(w, "this team still owns projects; transfer them to another team first")
			return
		}
		InternalError(w, "failed to delete group")
		return
	}

	NoContent(w)
}

// SetLimitsRequest is the body of a limits update. Every field is sent every
// time and null means "this team says nothing", so there is no ambiguity
// between clearing a limit and leaving it alone — the reason limits are their
// own endpoint rather than three more optional fields on the group PATCH,
// where an unrelated rename would have silently cleared them.
type SetLimitsRequest struct {
	StorageQuotaBytes *int64 `json:"storage_quota_bytes"`
	MaxFileSizeBytes  *int64 `json:"max_file_size_bytes"`
	DefaultTTLDays    *int   `json:"default_ttl_days"`
}

func (h *GroupHandler) SetLimits(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	var req SetLimitsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if err := h.limits.ValidateTTLDays(req.DefaultTTLDays); err != nil {
		BadRequest(w, err.Error())
		return
	}

	// Zero is not a stricter limit, it is an outage: nothing could be uploaded
	// and the reason would be invisible. Anyone meaning "unlimited" sends null.
	if (req.StorageQuotaBytes != nil && *req.StorageQuotaBytes <= 0) ||
		(req.MaxFileSizeBytes != nil && *req.MaxFileSizeBytes <= 0) ||
		(req.DefaultTTLDays != nil && *req.DefaultTTLDays <= 0) {
		BadRequest(w, "limits must be greater than zero; send null to leave one unset")
		return
	}

	group, err := h.groupRepo.Update(r.Context(), id, repository.GroupChanges{
		SetLimits: true, StorageQuotaBytes: req.StorageQuotaBytes, MaxFileSizeBytes: req.MaxFileSizeBytes, DefaultTTLDays: req.DefaultTTLDays,
	}, teamUpdateEvent(r))
	if err != nil {
		if errors.Is(err, repository.ErrGroupNotFound) {
			NotFound(w, "group not found")
			return
		}
		InternalError(w, "failed to update team limits")
		return
	}

	Success(w, group)
}

type GrantProjectRequest struct {
	ProjectID uuid.UUID  `json:"project_id"`
	Role      model.Role `json:"role"`
	RoleID    *uuid.UUID `json:"role_id,omitempty"`
}

// GrantProject gives a team a role over a project without making it the owner.
func (h *GroupHandler) GrantProject(w http.ResponseWriter, r *http.Request) {
	groupID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	var req GrantProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if req.ProjectID == uuid.Nil {
		BadRequest(w, "project_id is required")
		return
	}
	role, err := service.ResolveRole(r.Context(), h.roles, authorization.ScopeProject, req.RoleID, req.Role, "editor")
	if err != nil {
		BadRequest(w, "invalid role")
		return
	}

	group, err := h.groupRepo.GetByID(r.Context(), groupID)
	if err != nil {
		InternalError(w, "failed to get group")
		return
	}
	if group == nil {
		NotFound(w, "group not found")
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), req.ProjectID)
	if err != nil {
		InternalError(w, "failed to get project")
		return
	}
	if project == nil || project.PersonalOwnerID != nil {
		NotFound(w, "project not found")
		return
	}

	err = h.teamRepo.GrantAccessWithRoleID(r.Context(), groupID, req.ProjectID, role.ID, teamAccessEvent(r))
	if err != nil && !errors.Is(err, repository.ErrTeamAccessUnchanged) {
		InternalError(w, "failed to grant team access")
		return
	}

	NoContent(w)
}

func (h *GroupHandler) RevokeProject(w http.ResponseWriter, r *http.Request) {
	groupID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	projectID, err := uuid.Parse(chi.URLParam(r, "project_id"))
	if err != nil {
		BadRequest(w, "invalid project ID")
		return
	}

	err = h.teamRepo.RevokeAccess(r.Context(), groupID, projectID, teamAccessEvent(r))
	if err != nil && !errors.Is(err, repository.ErrTeamAccessUnchanged) && !errors.Is(err, repository.ErrGroupNotFound) {
		InternalError(w, "failed to revoke team access")
		return
	}

	NoContent(w)
}

func (h *GroupHandler) ListMembers(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	group, err := h.groupRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get group")
		return
	}
	if group == nil {
		NotFound(w, "group not found")
		return
	}

	members, err := h.groupRepo.ListMembers(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to list group members")
		return
	}

	List(w, members, nil)
}

type AddGroupMemberRequest struct {
	UserID uuid.UUID `json:"user_id"`
}

func (h *GroupHandler) AddMember(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	groupID, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	var req AddGroupMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.UserID == uuid.Nil {
		BadRequest(w, "user_id is required")
		return
	}

	group, err := h.groupRepo.GetByID(r.Context(), groupID)
	if err != nil {
		InternalError(w, "failed to get group")
		return
	}
	if group == nil {
		NotFound(w, "group not found")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), req.UserID)
	if err != nil {
		InternalError(w, "failed to get user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	if err := h.groupRepo.AddMember(r.Context(), groupID, req.UserID, teamMemberEvent(r, model.AuditTeamMemberAdd)); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "user already in group")
			return
		}
		InternalError(w, "failed to add group member")
		return
	}

	NoContent(w)
}

func (h *GroupHandler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	groupIDStr := chi.URLParam(r, "id")
	groupID, err := uuid.Parse(groupIDStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	userIDStr := chi.URLParam(r, "user_id")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	err = h.groupRepo.RemoveMember(r.Context(), groupID, userID, teamMemberEvent(r, model.AuditTeamMemberRemove))
	if err != nil && !errors.Is(err, repository.ErrNotGroupMember) {
		InternalError(w, "failed to remove group member")
		return
	}

	NoContent(w)
}

func teamAuditLog(r *http.Request, entry service.AuditEntry) *model.AuditLog {
	entry.UserID = &middleware.GetUserFromContext(r.Context()).ID
	return service.NewAuditLog(middleware.RequestFacts(r.Context()), entry)
}

func teamUpdateEvent(r *http.Request) repository.AuditEvent[repository.GroupUpdate] {
	return func(update repository.GroupUpdate) *model.AuditLog {
		before, after := update.Before, update.After
		return teamAuditLog(r, service.AuditEntry{
			Action:       model.AuditTeamUpdate,
			ResourceType: "team",
			ResourceID:   after.ID,
			Metadata: model.JSONB{
				"name":     after.Name,
				"old_name": before.Name, "new_name": after.Name,
				"old_description": before.Description, "new_description": after.Description,
				"old_storage_quota_bytes": before.StorageQuotaBytes, "new_storage_quota_bytes": after.StorageQuotaBytes,
				"old_max_file_size_bytes": before.MaxFileSizeBytes, "new_max_file_size_bytes": after.MaxFileSizeBytes,
				"old_default_ttl_days": before.DefaultTTLDays, "new_default_ttl_days": after.DefaultTTLDays,
			},
		})
	}
}

// teamShareEvent has the same details as a share that somebody revokes.
func teamShareEvent(r *http.Request) repository.AuditEvent[repository.RemovedGroupShare] {
	return func(share repository.RemovedGroupShare) *model.AuditLog {
		grant := share.Grant
		metadata := model.JSONB{
			"grant_id": grant.ID, "subject_type": grant.SubjectType, "subject_id": grant.SubjectID,
			"role": grant.Role, "role_id": grant.RoleID, "recipients": share.Group.Name,
		}
		if share.Name != "" {
			metadata["name"], metadata["path"] = share.Name, share.Path
		}
		return teamAuditLog(r, service.AuditEntry{
			Action:       model.AuditShareRevoke,
			ResourceType: string(grant.ResourceType),
			ResourceID:   grant.ResourceID,
			ProjectID:    grant.ProjectID,
			Metadata:     metadata,
		})
	}
}

func teamMemberEvent(r *http.Request, action model.AuditAction) repository.AuditEvent[repository.GroupMemberChange] {
	return func(change repository.GroupMemberChange) *model.AuditLog {
		return teamAuditLog(r, service.AuditEntry{
			Action:       action,
			ResourceType: "member",
			ResourceID:   change.UserID,
			Metadata: model.JSONB{
				"name": change.Name, "email": change.Email,
				"team": change.GroupName, "team_id": change.GroupID, "project_roles": change.ProjectRoles,
			},
		})
	}
}

func teamAccessEvent(r *http.Request) repository.AuditEvent[repository.TeamAccessChange] {
	return func(change repository.TeamAccessChange) *model.AuditLog {
		action, metadata := model.AuditTeamAccessUpdate, model.JSONB{"name": change.Group.Name}
		if change.Old != nil {
			metadata["old_role"], metadata["old_role_id"] = change.Old.Slug, change.Old.ID
		} else {
			action = model.AuditTeamAccessGrant
		}
		if change.New != nil {
			metadata["new_role"], metadata["new_role_id"] = change.New.Slug, change.New.ID
		} else {
			action = model.AuditTeamAccessRevoke
		}
		return teamAuditLog(r, service.AuditEntry{
			Action:       action,
			ResourceType: "team",
			ResourceID:   change.Group.ID,
			ProjectID:    change.ProjectID,
			Metadata:     metadata,
		})
	}
}
