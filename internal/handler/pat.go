package handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// PersonalAccessTokenHandler handles PAT endpoints
// Tokens are scoped to the current user.
type PersonalAccessTokenHandler struct {
	patRepo *repository.PersonalAccessTokenRepository
}

// NewPersonalAccessTokenHandler creates a new PersonalAccessTokenHandler
func NewPersonalAccessTokenHandler(patRepo *repository.PersonalAccessTokenRepository) *PersonalAccessTokenHandler {
	return &PersonalAccessTokenHandler{patRepo: patRepo}
}

// RegisterRoutes registers PAT routes
func (h *PersonalAccessTokenHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Delete("/{id}", h.Revoke)
}

// CreatePATRequest represents a request to create a PAT
type CreatePATRequest struct {
	Name      string  `json:"name"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// CreatePATResponse represents a PAT creation response
type CreatePATResponse struct {
	Token string                     `json:"token"`
	PAT   *model.PersonalAccessToken `json:"pat"`
}

// Create creates a new PAT
func (h *PersonalAccessTokenHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	var req CreatePATRequest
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

// List lists PATs for the current user
func (h *PersonalAccessTokenHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	tokens, total, err := h.patRepo.ListByUser(r.Context(), user.ID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list tokens")
		return
	}

	Paginated(w, tokens, total, limit, offset)
}

// Revoke revokes a PAT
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
		if err.Error() == "personal access token not found" {
			NotFound(w, "token not found")
			return
		}
		InternalError(w, "failed to revoke token")
		return
	}

	NoContent(w)
}
