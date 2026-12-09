package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ServiceAccountHandler manages accounts for automation on behalf of
// administrators.
type ServiceAccountHandler struct {
	userRepo *repository.UserRepository
	tokens   *PersonalAccessTokenHandler
}

func NewServiceAccountHandler(userRepo *repository.UserRepository, tokens *PersonalAccessTokenHandler) *ServiceAccountHandler {
	return &ServiceAccountHandler{userRepo: userRepo, tokens: tokens}
}

func (h *ServiceAccountHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Get("/{id}", h.Get)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.With(middleware.RequireAccountAuth).Post("/{id}/tokens", h.CreateToken)
}

func (h *ServiceAccountHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset := pageParams(r, 50, 100)

	accounts, total, err := h.userRepo.ListServiceAccounts(r.Context(), limit, offset)
	if err != nil {
		InternalError(w, "failed to list service accounts")
		return
	}

	Paginated(w, accounts, total, limit, offset)
}

func (h *ServiceAccountHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid service account ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get service account")
		return
	}
	if user == nil || !user.IsServiceAccount {
		NotFound(w, "service account not found")
		return
	}

	Success(w, user)
}

type CreateServiceAccountRequest struct {
	Name string `json:"name"`
}

func (h *ServiceAccountHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req CreateServiceAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	// A service-account address is an internal identifier. Accepting a real
	// address could link the account to a colleague's first OIDC sign-in and
	// bypass the human email allowlist.
	email := uuid.NewString() + "@" + repository.ServiceAccountDomain

	account, err := h.userRepo.CreateServiceAccount(r.Context(), req.Name, email)
	if err != nil {
		if isDuplicateError(err) {
			Conflict(w, "service account with this email already exists")
			return
		}
		InternalError(w, "failed to create service account")
		return
	}

	Created(w, account)
}

type UpdateServiceAccountRequest struct {
	Name *string `json:"name,omitempty"`
	// Service-account email is immutable to protect the email allowlist and
	// prevent linking to a colleague's OIDC identity.
}

func (h *ServiceAccountHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid service account ID")
		return
	}

	var req UpdateServiceAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get service account")
		return
	}
	if user == nil || !user.IsServiceAccount {
		NotFound(w, "service account not found")
		return
	}

	if req.Name != nil {
		user.Name = *req.Name
	}
	if err := h.userRepo.Update(r.Context(), user, repository.UserQuotaChanges{}); err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "service account not found")
			return
		}
		if isDuplicateError(err) {
			Conflict(w, "service account with this email already exists")
			return
		}
		InternalError(w, "failed to update service account")
		return
	}

	Success(w, user)
}

func (h *ServiceAccountHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid service account ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get service account")
		return
	}
	if user == nil || !user.IsServiceAccount {
		NotFound(w, "service account not found")
		return
	}

	if err := h.userRepo.Delete(r.Context(), id, middleware.RequestFacts(r.Context())); err != nil {
		if errors.Is(err, repository.ErrLastInstanceAdmin) {
			Conflict(w, err.Error())
			return
		}
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "service account not found")
			return
		}
		InternalError(w, "failed to delete service account")
		return
	}

	NoContent(w)
}

func (h *ServiceAccountHandler) CreateToken(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid service account ID")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get service account")
		return
	}
	if user == nil || !user.IsServiceAccount {
		NotFound(w, "service account not found")
		return
	}

	h.tokens.mint(w, r, user)
}
