package handler

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

type MemberHandler struct {
	mail       *service.MailService
	memberRepo *repository.MemberRepository
	userRepo   *repository.UserRepository
	roles      *repository.AuthorizationRepository
	authorizer *authorization.Evaluator
}

func NewMemberHandler(
	memberRepo *repository.MemberRepository,
	userRepo *repository.UserRepository,
	roles *repository.AuthorizationRepository,
	authorizer *authorization.Evaluator,
	mail *service.MailService,
) *MemberHandler {
	return &MemberHandler{
		mail:       mail,
		memberRepo: memberRepo,
		userRepo:   userRepo,
		roles:      roles,
		authorizer: authorizer,
	}
}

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

type AddMemberRequest struct {
	Email  string     `json:"email"`
	Role   model.Role `json:"role"`
	RoleID *uuid.UUID `json:"role_id,omitempty"`
}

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

	user, err := h.userRepo.GetByEmail(r.Context(), req.Email)
	if err != nil {
		InternalError(w, "failed to find user")
		return
	}
	if user == nil {
		NotFound(w, "user not found")
		return
	}

	existing, err := h.memberRepo.Get(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to check existing membership")
		return
	}
	if existing != nil {
		Conflict(w, "user is already a member")
		return
	}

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

	facts := middleware.RequestFacts(r.Context())
	if err := h.memberRepo.AddWithRoleID(r.Context(), member, role.ID, func(member *model.ProjectMember) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &currentUser.ID,
			Action:       model.AuditMemberAdd,
			ResourceType: "member",
			ResourceID:   member.UserID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"name": user.Name, "email": user.Email, "new_role": role.Slug, "new_role_id": role.ID},
		})
	}); err != nil {
		InternalError(w, "failed to add member")
		return
	}

	memberWithUser := &model.ProjectMemberWithUser{
		ProjectMember: *member,
		User:          user,
	}
	// For compatibility, role is viewer for custom assignments in the creation
	// response. role_id and role_name identify the assigned role.
	switch memberWithUser.Role {
	case model.RoleAdmin, model.RoleEditor, model.RoleUploader, model.RoleViewer:
	default:
		memberWithUser.Role = model.RoleViewer
	}

	h.mail.SendProjectAdded(currentUser, *member)
	Created(w, memberWithUser)
}

type UpdateRoleRequest struct {
	Role   model.Role `json:"role"`
	RoleID *uuid.UUID `json:"role_id,omitempty"`
}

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

	member, err := h.memberRepo.Get(r.Context(), project.ID, userID)
	if err != nil {
		InternalError(w, "failed to get member")
		return
	}
	if member == nil {
		NotFound(w, "member not found")
		return
	}

	metadata := h.memberAuditMetadata(r, userID)
	metadata["old_role"], metadata["old_role_id"] = member.Role, member.RoleID
	metadata["new_role"], metadata["new_role_id"] = role.Slug, role.ID
	facts := middleware.RequestFacts(r.Context())
	if err := h.memberRepo.UpdateRoleID(r.Context(), project.ID, userID, role.ID, func(id uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &currentUser.ID,
			Action:       model.AuditMemberUpdate,
			ResourceType: "member",
			ResourceID:   id,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to update role")
		return
	}

	member.RoleID = role.ID
	member.Role = model.Role(role.Slug)
	member.RoleName = role.DisplayName
	Success(w, member)
}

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

	if userID == project.OwnerID {
		BadRequest(w, "cannot remove owner from project")
		return
	}

	if userID == currentUser.ID {
		BadRequest(w, "cannot remove yourself")
		return
	}

	member, err := h.memberRepo.Get(r.Context(), project.ID, userID)
	if err != nil {
		InternalError(w, "failed to get member")
		return
	}
	if member == nil {
		NoContent(w)
		return
	}
	metadata := h.memberAuditMetadata(r, userID)
	metadata["old_role"], metadata["old_role_id"] = member.Role, member.RoleID
	facts := middleware.RequestFacts(r.Context())
	if err := h.memberRepo.Remove(r.Context(), project.ID, userID, func(id uuid.UUID) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &currentUser.ID,
			Action:       model.AuditMemberRemove,
			ResourceType: "member",
			ResourceID:   id,
			ProjectID:    project.ID,
			Metadata:     metadata,
		})
	}); err != nil {
		InternalError(w, "failed to remove member")
		return
	}

	NoContent(w)
}

func (h *MemberHandler) memberAuditMetadata(r *http.Request, id uuid.UUID) model.JSONB {
	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		slog.WarnContext(r.Context(), "failed to get audit member", "error", err)
	}
	if user == nil {
		return model.JSONB{}
	}
	return model.JSONB{"name": user.Name, "email": user.Email}
}
