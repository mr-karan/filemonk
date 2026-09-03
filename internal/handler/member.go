package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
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
}

// NewMemberHandler creates a new MemberHandler
func NewMemberHandler(
	memberRepo *repository.MemberRepository,
	userRepo *repository.UserRepository,
	auditService *service.AuditService,
) *MemberHandler {
	return &MemberHandler{
		memberRepo:   memberRepo,
		userRepo:     userRepo,
		auditService: auditService,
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
	Email string     `json:"email"`
	Role  model.Role `json:"role"`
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

	// Membership takes a narrower set than a share grant does: 'uploader' is
	// only meaningful over a single shared folder.
	if !req.Role.IsValidMemberRole() {
		BadRequest(w, "invalid role")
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
		Role:      req.Role,
	}

	if err := h.memberRepo.Add(r.Context(), member); err != nil {
		InternalError(w, "failed to add member")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       "member.add",
		ResourceType: "member",
		ResourceID:   user.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"email": user.Email, "role": string(req.Role)},
	})

	memberWithUser := &model.ProjectMemberWithUser{
		ProjectMember: *member,
		User:          user,
	}

	Created(w, memberWithUser)
}

// UpdateRoleRequest represents a request to update a member's role
type UpdateRoleRequest struct {
	Role model.Role `json:"role"`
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

	if !req.Role.IsValidMemberRole() {
		BadRequest(w, "invalid role")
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

	if err := h.memberRepo.UpdateRole(r.Context(), project.ID, userID, req.Role); err != nil {
		InternalError(w, "failed to update role")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       "member.update",
		ResourceType: "member",
		ResourceID:   userID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"old_role": string(member.Role), "new_role": string(req.Role)},
	})

	member.Role = req.Role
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
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &currentUser.ID,
		Action:       "member.remove",
		ResourceType: "member",
		ResourceID:   userID,
		ProjectID:    project.ID,
	})

	NoContent(w)
}
