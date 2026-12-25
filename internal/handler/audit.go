package handler

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
)

type AuditHandler struct {
	auditRepo *repository.AuditRepository
}

func NewAuditHandler(auditRepo *repository.AuditRepository) *AuditHandler {
	return &AuditHandler{auditRepo: auditRepo}
}

func (h *AuditHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
}

func (h *AuditHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	filter := repository.AuditQuery{
		ProjectID:              &project.ID,
		IncludePersonalDetails: user != nil && project.PersonalOwnerID != nil && *project.PersonalOwnerID == user.ID,
	}

	if action := r.URL.Query().Get("action"); action != "" {
		filter.Action = action
	}

	if userIDStr := r.URL.Query().Get("user_id"); userIDStr != "" {
		userID, err := uuid.Parse(userIDStr)
		if err == nil {
			filter.UserID = &userID
		}
	}

	if fromStr := r.URL.Query().Get("from"); fromStr != "" {
		from, err := time.Parse(time.RFC3339, fromStr)
		if err == nil {
			filter.From = &from
		}
	}

	if toStr := r.URL.Query().Get("to"); toStr != "" {
		to, err := time.Parse(time.RFC3339, toStr)
		if err == nil {
			filter.To = &to
		}
	}

	limit, offset, ok := pageParams(w, r, 50, 200)
	if !ok {
		return
	}

	filter.Limit = limit
	filter.Offset = offset

	logs, total, err := h.auditRepo.List(r.Context(), filter)
	if err != nil {
		InternalError(w, "failed to list audit logs")
		return
	}

	Paginated(w, logs, total, limit, offset)
}
