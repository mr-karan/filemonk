package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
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
	r.Get("/{id}", h.withAccount(h.get))
	r.Patch("/{id}", h.withAccount(h.update))
	r.Delete("/{id}", h.withAccount(h.delete))
	tokens := r.With(middleware.RequireAccountAuth)
	tokens.Get("/{id}/tokens", h.withAccount(h.tokens.list))
	tokens.Post("/{id}/tokens", h.withAccount(h.tokens.mint))
	tokens.Delete("/{id}/tokens/{tokenID}", h.withAccount(func(w http.ResponseWriter, r *http.Request, user *model.User) {
		h.tokens.revoke(w, r, user, chi.URLParam(r, "tokenID"))
	}))
}

func (h *ServiceAccountHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	accounts, total, err := h.userRepo.ListServiceAccounts(r.Context(), limit, offset)
	if err != nil {
		InternalError(w, "failed to list service accounts")
		return
	}

	Paginated(w, accounts, total, limit, offset)
}

func (h *ServiceAccountHandler) withAccount(next func(http.ResponseWriter, *http.Request, *model.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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

		next(w, r, user)
	}
}

func (h *ServiceAccountHandler) get(w http.ResponseWriter, r *http.Request, user *model.User) {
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

	if !requireName(w, &req.Name) {
		return
	}

	// A service-account address is an internal identifier. Accepting a real
	// address could link the account to a colleague's first OIDC sign-in and
	// bypass the human email allowlist.
	email := uuid.NewString() + "@" + repository.ServiceAccountDomain

	facts := middleware.RequestFacts(r.Context())
	account, err := h.userRepo.CreateServiceAccount(r.Context(), req.Name, email, func(account *model.User) *model.AuditLog {
		return serviceAccountLog(facts, model.AuditServiceAccountCreate, account)
	})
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

func (h *ServiceAccountHandler) update(w http.ResponseWriter, r *http.Request, user *model.User) {
	var req UpdateServiceAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name != nil && *req.Name != user.Name {
		if !requireName(w, req.Name) {
			return
		}
		user.Name = *req.Name
	}
	if err := h.userRepo.Update(r.Context(), user, repository.UserQuotaChanges{}, adminRightsEvent(r), serviceAccountRenameEvent(r)); err != nil {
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

func (h *ServiceAccountHandler) delete(w http.ResponseWriter, r *http.Request, user *model.User) {
	if err := h.userRepo.Delete(r.Context(), user.ID, middleware.RequestFacts(r.Context()), userDeletionEvent(r)); err != nil {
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

// serviceAccountRenameEvent returns no event for an update that kept the name,
// or for a person's account.
func serviceAccountRenameEvent(r *http.Request) repository.AuditEvent[repository.UserUpdate] {
	facts := middleware.RequestFacts(r.Context())
	return func(update repository.UserUpdate) *model.AuditLog {
		if !update.After.IsServiceAccount || update.Before.Name == update.After.Name {
			return nil
		}
		return serviceAccountLog(facts, model.AuditServiceAccountRename, update.After)
	}
}

func serviceAccountLog(facts model.RequestFacts, action model.AuditAction, account *model.User) *model.AuditLog {
	return service.NewAuditLog(facts, service.AuditEntry{
		Action: action, ResourceType: "service_account", ResourceID: account.ID,
		Metadata: model.JSONB{"name": account.Name, "email": account.Email},
	})
}
