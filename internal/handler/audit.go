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

	if value := r.URL.Query().Get("user_id"); value != "" {
		userID, err := uuid.Parse(value)
		if err != nil {
			BadRequest(w, "user_id must be a UUID")
			return
		}
		filter.UserID = &userID
	}

	for _, bound := range []struct {
		name   string
		target **time.Time
	}{{"from", &filter.From}, {"to", &filter.To}} {
		value := r.URL.Query().Get(bound.name)
		if value == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, value)
		if err != nil {
			BadRequest(w, bound.name+" must be a time such as 2026-01-31T00:00:00Z")
			return
		}
		*bound.target = &at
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

	List(w, logs, &Page{Total: total, Limit: limit, Offset: offset})
}
