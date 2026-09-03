package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ServiceAccountHandler handles service account endpoints
// Service accounts are admin-managed users.
type ServiceAccountHandler struct {
	userRepo *repository.UserRepository
	patRepo  *repository.PersonalAccessTokenRepository
}

// NewServiceAccountHandler creates a new ServiceAccountHandler
func NewServiceAccountHandler(userRepo *repository.UserRepository, patRepo *repository.PersonalAccessTokenRepository) *ServiceAccountHandler {
	return &ServiceAccountHandler{userRepo: userRepo, patRepo: patRepo}
}

// RegisterRoutes registers service account routes
func (h *ServiceAccountHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Get("/{id}", h.Get)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.Post("/{id}/tokens", h.CreateToken)
}

// List lists service accounts
func (h *ServiceAccountHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	accounts, total, err := h.userRepo.ListServiceAccounts(r.Context(), limit, offset)
	if err != nil {
		InternalError(w, "failed to list service accounts")
		return
	}

	Paginated(w, accounts, total, limit, offset)
}

// Get returns a service account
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

// CreateServiceAccountRequest represents a request to create a service account
type CreateServiceAccountRequest struct {
	Name string `json:"name"`
	// No email field. The address is synthesised — see Create for why letting
	// a caller choose it is a shadow-account primitive.
}

// Create creates a service account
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

	// The address is always synthesised, never taken from the request.
	//
	// A service account is a credential for a script, not a mailbox, so the
	// address is only ever an internal identifier. Letting a caller choose it
	// was a real hole: an administrator could name one after a colleague's
	// real address, and once OIDC is enabled that account is what the
	// colleague's first sign-in links to — a shadow account with whatever
	// access the service account was given.
	//
	// Synthesising also keeps service accounts outside the human email
	// allowlist by construction rather than by an exemption somebody has to
	// remember.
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

// UpdateServiceAccountRequest represents a request to update a service account
type UpdateServiceAccountRequest struct {
	Name *string `json:"name,omitempty"`
	// No email field, and deliberately not a working one.
	//
	// It used to be accepted and echoed back in the response as though saved,
	// while the underlying query never wrote the column — a lie rather than a
	// bug. Making it work would have been worse: it would be a way around the
	// email allowlist and, with OIDC on, a way to point a service account at a
	// colleague's address. Email is immutable here, and several other controls
	// lean on that.
}

// Update updates a service account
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
	if err := h.userRepo.Update(r.Context(), user); err != nil {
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

// Delete deletes a service account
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

	if err := h.userRepo.Delete(r.Context(), id); err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			NotFound(w, "service account not found")
			return
		}
		InternalError(w, "failed to delete service account")
		return
	}

	NoContent(w)
}

// CreateServiceAccountTokenRequest represents a request to create a PAT for a service account
type CreateServiceAccountTokenRequest struct {
	Name      string  `json:"name"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// CreateToken creates a PAT for a service account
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

	var req CreateServiceAccountTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	var expiresAtPtr *time.Time
	if req.ExpiresAt != nil {
		expiresAt, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			BadRequest(w, "invalid expires_at")
			return
		}
		expiresAtPtr = &expiresAt
	}

	pat, token, err := h.patRepo.Create(r.Context(), user.ID, req.Name, expiresAtPtr)
	if err != nil {
		InternalError(w, "failed to create token")
		return
	}

	Created(w, CreatePATResponse{Token: token, PAT: pat})
}
