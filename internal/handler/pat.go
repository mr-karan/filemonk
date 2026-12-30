package handler

import (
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
	"github.com/mr-karan/filemonk/internal/service"
)

// PersonalAccessTokenHandler manages credentials for the signed-in user or a validated service account.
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
	h.mint(w, r, middleware.User(r.Context()))
}

func (h *PersonalAccessTokenHandler) mint(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req CreatePATRequest
	if !decodeJSON(w, r, &req) {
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
	if scope.Admin && (!user.IsAdmin || user.IsServiceAccount) {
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
			NotFound(w, "project")
			return
		}

		principal := authorization.PrincipalFromUser(user)
		principal.IsInstanceAdmin = false
		err = h.authorizer.Require(r.Context(), principal, authorization.ActionProjectRead, authorization.ProjectResource(project.ID))
		if authorization.IsDenied(err) {
			NotFound(w, "project")
			return
		}
		if err != nil {
			InternalError(w, "failed to authorize project")
			return
		}
		scope.ProjectID = &project.ID
	}
	pat, token, err := h.patRepo.Create(r.Context(), user.ID, req.Name, expiresAtPtr, scope, tokenEvent(r, model.AuditTokenIssue, user))
	if err != nil {
		InternalError(w, "failed to create token")
		return
	}

	if scope.ProjectID != nil {
		pat.ProjectSlug = &slug
	}
	Created(w, CreatePATResponse{Token: token, PAT: pat})
}

// WhoAmI describes the account and the token behind the request. Token is absent
// for a browser session.
type WhoAmI struct {
	User  *model.User                `json:"user"`
	Token *model.PersonalAccessToken `json:"token,omitempty"`
}

// WhoAmI also answers a token that is limited to one project, which cannot call
// /users/me.
func (h *PersonalAccessTokenHandler) WhoAmI(w http.ResponseWriter, r *http.Request) {
	reply := WhoAmI{User: middleware.User(r.Context())}
	if id, ok := middleware.TokenID(r.Context()); ok {
		token, err := h.patRepo.GetByID(r.Context(), id)
		if err != nil || token == nil {
			InternalError(w, "failed to load token")
			return
		}
		if token.ProjectID != nil && token.ProjectSlug == nil {
			project, err := h.projects.GetByID(r.Context(), *token.ProjectID)
			if err != nil {
				InternalError(w, "failed to load project")
				return
			}
			if project != nil {
				token.ProjectSlug = &project.Slug
			}
		}
		reply.Token = token
	}
	Success(w, reply)
}

func (h *PersonalAccessTokenHandler) List(w http.ResponseWriter, r *http.Request) {
	h.list(w, r, middleware.User(r.Context()))
}

func (h *PersonalAccessTokenHandler) list(w http.ResponseWriter, r *http.Request, user *model.User) {
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	tokens, total, err := h.patRepo.ListByUser(r.Context(), user.ID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list tokens")
		return
	}

	List(w, tokens, &Page{Total: total, Limit: limit, Offset: offset})
}

func (h *PersonalAccessTokenHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	h.revoke(w, r, middleware.User(r.Context()), chi.URLParam(r, "id"))
}

func (h *PersonalAccessTokenHandler) revoke(w http.ResponseWriter, r *http.Request, user *model.User, idStr string) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid token ID")
		return
	}

	if err := h.patRepo.Revoke(r.Context(), id, user.ID, tokenEvent(r, model.AuditTokenRevoke, user)); err != nil {
		if errors.Is(err, repository.ErrPersonalAccessTokenNotFound) {
			NotFound(w, "token")
			return
		}
		InternalError(w, "failed to revoke token")
		return
	}

	NoContent(w)
}

func tokenEvent(r *http.Request, action model.AuditAction, owner *model.User) repository.AuditEvent[*model.PersonalAccessToken] {
	facts := middleware.RequestFacts(r.Context())
	return func(pat *model.PersonalAccessToken) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			Action: action, ResourceType: "token", ResourceID: pat.ID,
			Metadata: pat.AuditMetadata(owner.Name),
		})
	}
}
