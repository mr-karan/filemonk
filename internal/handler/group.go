package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// GroupHandler handles group endpoints
// Groups are org-wide and managed by system admins.
type GroupHandler struct {
	groupRepo   *repository.GroupRepository
	userRepo    *repository.UserRepository
	teamRepo    *repository.TeamRepository
	projectRepo *repository.ProjectRepository
	roles       *repository.AuthorizationRepository
}

func (h *GroupHandler) WithRoles(roles *repository.AuthorizationRepository) *GroupHandler {
	h.roles = roles
	return h
}

// NewGroupHandler creates a new GroupHandler
func NewGroupHandler(
	groupRepo *repository.GroupRepository,
	userRepo *repository.UserRepository,
	teamRepo *repository.TeamRepository,
	projectRepo *repository.ProjectRepository,
) *GroupHandler {
	return &GroupHandler{
		groupRepo:   groupRepo,
		userRepo:    userRepo,
		teamRepo:    teamRepo,
		projectRepo: projectRepo,
	}
}

// List lists groups
func (h *GroupHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	search := r.URL.Query().Get("query")

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	groups, total, err := h.groupRepo.List(r.Context(), search, limit, offset)
	if err != nil {
		InternalError(w, "failed to list groups")
		return
	}

	Paginated(w, groups, total, limit, offset)
}

// Get returns a group by ID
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

// CreateGroupRequest represents a request to create a group
type CreateGroupRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

// Create creates a new group
func (h *GroupHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	var req CreateGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name == "" {
		BadRequest(w, "name is required")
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

	if err := h.groupRepo.Create(r.Context(), group); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "group with this name already exists")
			return
		}
		InternalError(w, "failed to create group")
		return
	}

	Created(w, group)
}

// UpdateGroupRequest represents a request to update a group
type UpdateGroupRequest struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
}

// Update updates a group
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

	if req.Name != nil {
		group.Name = *req.Name
	}
	if req.Description != nil {
		group.Description = *req.Description
	}

	if err := h.groupRepo.Update(r.Context(), group); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "group with this name already exists")
			return
		}
		InternalError(w, "failed to update group")
		return
	}

	Success(w, group)
}

// Delete deletes a group
func (h *GroupHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid group ID")
		return
	}

	if err := h.groupRepo.Delete(r.Context(), id); err != nil {
		if errors.Is(err, repository.ErrGroupOwnsProjects) {
			Conflict(w, "this team still owns projects; transfer them to another team first")
			return
		}
		if err.Error() == "group not found" {
			NotFound(w, "group not found")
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

// SetLimits replaces the limits a team hands down to its projects.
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

	// Zero is not a stricter limit, it is an outage: nothing could be uploaded
	// and the reason would be invisible. Anyone meaning "unlimited" sends null.
	if (req.StorageQuotaBytes != nil && *req.StorageQuotaBytes <= 0) ||
		(req.MaxFileSizeBytes != nil && *req.MaxFileSizeBytes <= 0) ||
		(req.DefaultTTLDays != nil && *req.DefaultTTLDays <= 0) {
		BadRequest(w, "limits must be greater than zero; send null to leave one unset")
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

	group.StorageQuotaBytes = req.StorageQuotaBytes
	group.MaxFileSizeBytes = req.MaxFileSizeBytes
	group.DefaultTTLDays = req.DefaultTTLDays

	if err := h.groupRepo.Update(r.Context(), group); err != nil {
		InternalError(w, "failed to update team limits")
		return
	}

	Success(w, group)
}

// GrantProjectRequest is the body of a team access grant.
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
	role, err := resolveRoleSelection(r.Context(), h.roles, authorization.ScopeProject, req.RoleID, req.Role, "editor")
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
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	if err := h.teamRepo.GrantAccessWithRoleID(r.Context(), groupID, req.ProjectID, role.ID); err != nil {
		InternalError(w, "failed to grant team access")
		return
	}

	NoContent(w)
}

// RevokeProject removes a team's access to a project.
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

	if err := h.teamRepo.RevokeAccess(r.Context(), groupID, projectID); err != nil {
		InternalError(w, "failed to revoke team access")
		return
	}

	NoContent(w)
}

// ListMembers lists group members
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

	Success(w, members)
}

// AddGroupMemberRequest represents a request to add a group member
type AddGroupMemberRequest struct {
	UserID uuid.UUID `json:"user_id"`
}

// AddMember adds a member to a group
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

	if err := h.groupRepo.AddMember(r.Context(), groupID, req.UserID); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "user already in group")
			return
		}
		InternalError(w, "failed to add group member")
		return
	}

	NoContent(w)
}

// RemoveMember removes a member from a group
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

	if err := h.groupRepo.RemoveMember(r.Context(), groupID, userID); err != nil {
		if err.Error() == "member not found" {
			NotFound(w, "member not found")
			return
		}
		InternalError(w, "failed to remove group member")
		return
	}

	NoContent(w)
}
