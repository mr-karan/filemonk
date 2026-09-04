package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

var roleSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,99}$`)

// RoleHandler manages custom project and share roles. Built-in roles are
// listed but immutable, so upgrades can safely evolve their permission sets.
type RoleHandler struct {
	roles *repository.AuthorizationRepository
	audit *service.AuditService
}

func NewRoleHandler(roles *repository.AuthorizationRepository, audit *service.AuditService) *RoleHandler {
	return &RoleHandler{roles: roles, audit: audit}
}

func (h *RoleHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Get("/permissions", h.ListPermissions)
	r.Post("/", h.Create)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
}

func (h *RoleHandler) List(w http.ResponseWriter, r *http.Request) {
	scope, ok := roleScope(r.URL.Query().Get("scope"), true)
	if !ok {
		BadRequest(w, "invalid role scope")
		return
	}
	roles, err := h.roles.ListRoles(r.Context(), string(scope))
	if err != nil {
		InternalError(w, "failed to list roles")
		return
	}
	Success(w, roles)
}

func (h *RoleHandler) ListPermissions(w http.ResponseWriter, r *http.Request) {
	scope, ok := roleScope(r.URL.Query().Get("scope"), false)
	if !ok {
		BadRequest(w, "invalid role scope")
		return
	}

	definitions := make([]authorization.PermissionDefinition, 0)
	for _, definition := range authorization.Catalogue() {
		if authorization.Permission(definition.Code).ValidForScope(scope) {
			definitions = append(definitions, definition)
		}
	}
	Success(w, definitions)
}

type roleRequest struct {
	Slug        string   `json:"slug"`
	Scope       string   `json:"scope"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	Permissions []string `json:"permissions"`
}

func (h *RoleHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req roleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	role, err := roleFromRequest(req)
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	created, err := h.roles.CreateRole(r.Context(), role)
	if err != nil {
		if isDuplicateError(err) {
			Conflict(w, "a role with this slug already exists in that scope")
			return
		}
		InternalError(w, "failed to create role")
		return
	}
	h.log(r, "role.create", created)
	Created(w, created)
}

func (h *RoleHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid role ID")
		return
	}
	existing, err := h.roles.GetRole(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get role")
		return
	}
	if existing == nil {
		NotFound(w, "role not found")
		return
	}
	if existing.BuiltIn {
		BadRequest(w, "built-in roles cannot be changed")
		return
	}

	var req roleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	// Scope and slug are stable identifiers because existing assignments and
	// audit entries refer to them.
	req.Scope = existing.Scope
	req.Slug = existing.Slug
	role, err := roleFromRequest(req)
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	role.ID = id
	updated, err := h.roles.UpdateRole(r.Context(), role)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrRoleNotFound):
			NotFound(w, "role not found")
		case errors.Is(err, repository.ErrRoleBuiltIn):
			BadRequest(w, "built-in roles cannot be changed")
		case isDuplicateError(err):
			Conflict(w, "a role with this slug already exists in that scope")
		default:
			InternalError(w, "failed to update role")
		}
		return
	}
	h.log(r, "role.update", updated)
	Success(w, updated)
}

func (h *RoleHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid role ID")
		return
	}
	role, err := h.roles.GetRole(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get role")
		return
	}
	if role == nil {
		NotFound(w, "role not found")
		return
	}
	if err := h.roles.DeleteRole(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, repository.ErrRoleNotFound):
			NotFound(w, "role not found")
		case errors.Is(err, repository.ErrRoleBuiltIn):
			BadRequest(w, "built-in roles cannot be deleted")
		case errors.Is(err, repository.ErrRoleInUse):
			Conflict(w, "role is assigned and cannot be deleted")
		default:
			InternalError(w, "failed to delete role")
		}
		return
	}
	h.log(r, "role.delete", role)
	NoContent(w)
}

func roleFromRequest(req roleRequest) (repository.RoleDefinition, error) {
	req.Slug = strings.ToLower(strings.TrimSpace(req.Slug))
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.Description = strings.TrimSpace(req.Description)
	scope, ok := roleScope(req.Scope, false)
	if !ok {
		return repository.RoleDefinition{}, errors.New("scope must be project or share")
	}
	if !roleSlugPattern.MatchString(req.Slug) {
		return repository.RoleDefinition{}, errors.New("slug must be 2-100 lowercase letters, numbers, underscores, or hyphens")
	}
	if req.DisplayName == "" || len(req.DisplayName) > 255 {
		return repository.RoleDefinition{}, errors.New("display_name must be 1-255 characters")
	}
	if len(req.Description) > 2000 {
		return repository.RoleDefinition{}, errors.New("description must not exceed 2000 characters")
	}

	seen := make(map[string]struct{}, len(req.Permissions))
	permissions := make([]string, 0, len(req.Permissions))
	for _, code := range req.Permissions {
		code = strings.TrimSpace(code)
		if _, duplicate := seen[code]; duplicate {
			continue
		}
		permission := authorization.Permission(code)
		if !permission.ValidForScope(scope) {
			return repository.RoleDefinition{}, errors.New("permission is not valid for the role scope")
		}
		seen[code] = struct{}{}
		permissions = append(permissions, code)
	}
	if scope == authorization.ScopeProject {
		if _, ok := seen[string(authorization.PermissionFor(authorization.ActionProjectRead))]; !ok {
			return repository.RoleDefinition{}, errors.New("project roles must include project.read")
		}
	}

	return repository.RoleDefinition{
		Slug:        req.Slug,
		Scope:       string(scope),
		DisplayName: req.DisplayName,
		Description: req.Description,
		Permissions: permissions,
	}, nil
}

func roleScope(value string, allowEmpty bool) (authorization.Scope, bool) {
	scope := authorization.Scope(strings.TrimSpace(value))
	if allowEmpty && scope == "" {
		return "", true
	}
	return scope, scope == authorization.ScopeProject || scope == authorization.ScopeShare
}

func (h *RoleHandler) log(r *http.Request, action string, role *repository.RoleDefinition) {
	if h.audit == nil || role == nil {
		return
	}
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		return
	}
	h.audit.LogWithRequest(r, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       action,
		ResourceType: "role",
		ResourceID:   role.ID,
		Metadata: model.JSONB{
			"slug":  role.Slug,
			"scope": role.Scope,
		},
	})
}

func resolveRoleSelection(
	ctx context.Context,
	roles *repository.AuthorizationRepository,
	scope authorization.Scope,
	roleID *uuid.UUID,
	legacy model.Role,
	defaultSlug string,
) (*repository.RoleDefinition, error) {
	if roles == nil {
		return nil, errors.New("role repository is unavailable")
	}
	if roleID != nil && *roleID != uuid.Nil {
		role, err := roles.GetRole(ctx, *roleID)
		if err != nil {
			return nil, err
		}
		if role == nil || role.Scope != string(scope) {
			return nil, repository.ErrRoleNotFound
		}
		return role, nil
	}
	slug := string(legacy)
	if slug == "" {
		slug = defaultSlug
	}
	role, err := roles.GetRoleByScopeAndSlug(ctx, string(scope), slug)
	if err != nil {
		return nil, err
	}
	if role == nil {
		return nil, repository.ErrRoleNotFound
	}
	return role, nil
}

func canAssignRole(
	ctx context.Context,
	roles *repository.AuthorizationRepository,
	user *model.User,
	projectID uuid.UUID,
	role *repository.RoleDefinition,
) (bool, error) {
	if user == nil || role == nil {
		return false, nil
	}
	if user.IsAdmin {
		return true, nil
	}
	access, err := roles.ResolveEffectiveAccess(ctx, user.ID, projectID, string(authorization.ResourceProject), nil)
	if err != nil {
		return false, err
	}
	granted := make(map[string]struct{}, len(access.PermissionCodes))
	for _, code := range access.PermissionCodes {
		granted[code] = struct{}{}
	}
	for _, code := range role.Permissions {
		if _, ok := granted[code]; !ok {
			return false, nil
		}
	}
	return true, nil
}
