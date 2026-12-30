package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// ConnectedAppHandler lets people see and end the access of connected apps.
type ConnectedAppHandler struct {
	apps *repository.ConnectedAppRepository
}

func NewConnectedAppHandler(apps *repository.ConnectedAppRepository) *ConnectedAppHandler {
	return &ConnectedAppHandler{apps: apps}
}

func (h *ConnectedAppHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Delete("/{id}", h.Disconnect)
}

func (h *ConnectedAppHandler) List(w http.ResponseWriter, r *http.Request) {
	apps, err := h.apps.ListByUser(r.Context(), middleware.User(r.Context()).ID)
	if err != nil {
		InternalError(w, "failed to list connected apps")
		return
	}
	List(w, apps, nil)
}

func (h *ConnectedAppHandler) Disconnect(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid app ID")
		return
	}
	user := middleware.User(r.Context())
	facts := middleware.RequestFacts(r.Context())
	err = h.apps.Disconnect(r.Context(), id, user.ID, func(app *model.ConnectedApp) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			Action: model.AuditAppDisconnect, ResourceType: "app", ResourceID: app.ID,
			Metadata: app.AuditMetadata(user.Name),
		})
	})
	if errors.Is(err, repository.ErrConnectedAppNotFound) {
		NotFound(w, "connected app not found")
		return
	}
	if err != nil {
		InternalError(w, "failed to disconnect app")
		return
	}
	NoContent(w)
}
