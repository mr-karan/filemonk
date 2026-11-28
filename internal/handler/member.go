package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// MemberHandler handles project member endpoints
type MemberHandler struct {
	memberRepo   *repository.MemberRepository
	userRepo     *repository.UserRepository
	auditService *service.AuditService
	roles        *repository.AuthorizationRepository
	authorizer   *authorization.Evaluator
}

// NewMemberHandler creates a new MemberHandler
func NewMemberHandler(
	memberRepo *repository.MemberRepository,
	userRepo *repository.UserRepository,
	auditService *service.AuditService,
	roles *repository.AuthorizationRepository,
	authorizer *authorization.Evaluator,
) *MemberHandler {
	return &MemberHandler{
		memberRepo:   memberRepo,
		userRepo:     userRepo,
		auditService: auditService,
		roles:        roles,
		authorizer:   authorizer,
	}
}

// List lists all members of a project
func (h *MemberHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	members, err := h.memberRepo.ListByProject(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to list members")
		return
	}

	Success(w, members)
}

// AddMemberRequest represents a request to add a member
type AddMemberRequest struct {
	Email  string     `json:"email"`
	Role   model.Role `json:"role"`
	RoleID *uuid.UUID `json:"role_id,omitempty"`
}

// Add adds a member to a project
func (h *MemberHandler) Add(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	currentUser := middleware.GetUserFromContext(r.Context())

	var req AddMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Email == "" {
		BadRequest(w, "email is required")
		return
	}

	role, err := resolveRoleSelection(r.Context(), h.roles, authorization.ScopeProject, req.RoleID, req.Role, "viewer")
	if err != nil {
		BadRequest(w, "invalid role")
		return
	}
	allowed, err := h.authorizer.CanAssignRole(r.Context(), authorization.PrincipalFromUser(currentUser), project.ID, role.Permissions)
	if err != nil {
		InternalError(w, "failed to validate role assignment")
		return
	}
	if !allowed {
		Forbidden(w, "cannot assign a role with permissions you do not have")
		return
	}

	// Find user by email
	user, err := h.userRepo.GetByEmail(r.Context(), req.Email)
	if err != nil {
		InternalError(w, "failed to find user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	// Check if already a member
	existing, err := h.memberRepo.Get(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to check existing membership")
		return
	}
	if existing != nil {
		Conflict(w, "user is already a member")
		return
	}

	// Check if trying to add owner
	if user.ID == project.OwnerID {
		Conflict(w, "owner is always an admin")
		return
	}

	member := &model.ProjectMember{
		ProjectID: project.ID,
		UserID:    user.ID,
		RoleID:    role.ID,
		Role:      model.Role(role.Slug),
		RoleName:  role.DisplayName,
	}

	if err := h.memberRepo.AddWithRoleID(r.Context(), member, role.ID); err != nil {
		InternalError(w, "failed to add member")
		return
	}

	// Log audit event
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       model.AuditMemberAdd,
		ResourceType: "member",
		ResourceID:   user.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"email": user.Email, "role": role.Slug, "role_id": role.ID.String()},
	})

	memberWithUser := &model.ProjectMemberWithUser{
		ProjectMember: *member,
		User:          user,
	}
	// The creation response has always exposed custom assignments as viewer
	// in role. role_id and role_name still describe the assigned role.
	switch memberWithUser.Role {
	case model.RoleAdmin, model.RoleEditor, model.RoleUploader, model.RoleViewer:
	default:
		memberWithUser.Role = model.RoleViewer
	}

	Created(w, memberWithUser)
}

// UpdateRoleRequest represents a request to update a member's role
type UpdateRoleRequest struct {
	Role   model.Role `json:"role"`
	RoleID *uuid.UUID `json:"role_id,omitempty"`
}

// UpdateRole updates a member's role
func (h *MemberHandler) UpdateRole(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	currentUser := middleware.GetUserFromContext(r.Context())

	userIDStr := chi.URLParam(r, "user_id")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	// Cannot change owner's role
	if userID == project.OwnerID {
		BadRequest(w, "cannot change owner's role")
		return
	}

	var req UpdateRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	role, err := resolveRoleSelection(r.Context(), h.roles, authorization.ScopeProject, req.RoleID, req.Role, "")
	if err != nil {
		BadRequest(w, "invalid role")
		return
	}
	allowed, err := h.authorizer.CanAssignRole(r.Context(), authorization.PrincipalFromUser(currentUser), project.ID, role.Permissions)
	if err != nil {
		InternalError(w, "failed to validate role assignment")
		return
	}
	if !allowed {
		Forbidden(w, "cannot assign a role with permissions you do not have")
		return
	}

	// Check if member exists
	member, err := h.memberRepo.Get(r.Context(), project.ID, userID)
	if err != nil {
		InternalError(w, "failed to get member")
		return
	}
	if member == nil {
		NotFound(w, "member not found")
		return
	}

	if err := h.memberRepo.UpdateRoleID(r.Context(), project.ID, userID, role.ID); err != nil {
		InternalError(w, "failed to update role")
		return
	}

	// Log audit event
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       model.AuditMemberUpdate,
		ResourceType: "member",
		ResourceID:   userID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"old_role": string(member.Role), "old_role_id": member.RoleID.String(), "new_role": role.Slug, "new_role_id": role.ID.String()},
	})

	member.RoleID = role.ID
	member.Role = model.Role(role.Slug)
	member.RoleName = role.DisplayName
	Success(w, member)
}

// Remove removes a member from a project
func (h *MemberHandler) Remove(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	currentUser := middleware.GetUserFromContext(r.Context())

	userIDStr := chi.URLParam(r, "user_id")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		BadRequest(w, "invalid user ID")
		return
	}

	// Cannot remove owner
	if userID == project.OwnerID {
		BadRequest(w, "cannot remove owner from project")
		return
	}

	// Cannot remove yourself through the member-management endpoint.
	if userID == currentUser.ID {
		BadRequest(w, "cannot remove yourself")
		return
	}

	if err := h.memberRepo.Remove(r.Context(), project.ID, userID); err != nil {
		InternalError(w, "failed to remove member")
		return
	}

	// Log audit event
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       model.AuditMemberRemove,
		ResourceType: "member",
		ResourceID:   userID,
		ProjectID:    project.ID,
	})

	NoContent(w)
}
