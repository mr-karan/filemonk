package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// PersonalAccessTokenHandler scopes tokens to the current user.
type PersonalAccessTokenHandler struct {
	patRepo    *repository.PersonalAccessTokenRepository
	projects   *repository.ProjectRepository
	authorizer *authorization.Evaluator
}

func NewPersonalAccessTokenHandler(patRepo *repository.PersonalAccessTokenRepository, projects *repository.ProjectRepository, authorizer *authorization.Evaluator) *PersonalAccessTokenHandler {
	return &PersonalAccessTokenHandler{patRepo: patRepo, projects: projects, authorizer: authorizer}
}

func (h *PersonalAccessTokenHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Delete("/{id}", h.Revoke)
}

type CreatePATRequest struct {
	Name        string  `json:"name"`
	ExpiresAt   *string `json:"expires_at,omitempty"`
	ProjectSlug string  `json:"project_slug,omitempty"`
	ReadOnly    *bool   `json:"read_only,omitempty"`
	Admin       bool    `json:"admin,omitempty"`
}

type CreatePATResponse struct {
	Token string                     `json:"token"`
	PAT   *model.PersonalAccessToken `json:"pat"`
}

func (h *PersonalAccessTokenHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	h.mint(w, r, user)
}

func (h *PersonalAccessTokenHandler) mint(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req CreatePATRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 255 {
		BadRequest(w, "name must contain 1 to 255 characters")
		return
	}

	var expiresAtPtr *time.Time
	if req.ExpiresAt != nil {
		expiresAt, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil || !expiresAt.After(time.Now()) {
			BadRequest(w, "expires_at must be a future timestamp")
			return
		}
		expiresAtPtr = &expiresAt
	}

	scope := model.PATScope{ReadOnly: req.ReadOnly == nil || *req.ReadOnly, Admin: req.Admin}
	slug := strings.TrimSpace(req.ProjectSlug)
	if scope.Admin && !user.IsAdmin {
		Forbidden(w, "only instance administrators can create admin tokens")
		return
	}
	if scope.Admin && slug != "" {
		BadRequest(w, "admin access cannot be limited to a single project")
		return
	}
	if slug != "" {
		project, err := h.projects.GetBySlug(r.Context(), slug)
		if err != nil {
			InternalError(w, "failed to load project")
			return
		}
		if project == nil {
			NotFound(w, "project not found")
			return
		}

		principal := authorization.PrincipalFromUser(user)
		principal.IsInstanceAdmin = false
		err = h.authorizer.Require(r.Context(), principal, authorization.ActionProjectRead, authorization.ProjectResource(project.ID))
		if authorization.IsDenied(err) {
			NotFound(w, "project not found")
			return
		}
		if err != nil {
			InternalError(w, "failed to authorize project")
			return
		}
		scope.ProjectID = &project.ID
	}
	pat, token, err := h.patRepo.Create(r.Context(), user.ID, req.Name, expiresAtPtr, scope)
	if err != nil {
		InternalError(w, "failed to create token")
		return
	}

	if scope.ProjectID != nil {
		pat.ProjectSlug = &slug
	}
	Created(w, CreatePATResponse{Token: token, PAT: pat})
}

func (h *PersonalAccessTokenHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	limit, offset := pageParams(r, 50, 100)

	tokens, total, err := h.patRepo.ListByUser(r.Context(), user.ID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list tokens")
		return
	}

	Paginated(w, tokens, total, limit, offset)
}

func (h *PersonalAccessTokenHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid token ID")
		return
	}

	if err := h.patRepo.Revoke(r.Context(), id, user.ID); err != nil {
		if errors.Is(err, repository.ErrPersonalAccessTokenNotFound) {
			NotFound(w, "token not found")
			return
		}
		InternalError(w, "failed to revoke token")
		return
	}

	NoContent(w)
}
