package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// SettingsHandler exposes administrator-editable runtime settings, the
// read-only bootstrap configuration behind them, and the storage locations.
type SettingsHandler struct {
	settings *service.SettingsService
	audit    *service.AuditService
	// system is built once at startup and is already redacted. It is a value,
	// not the Config it came from, so no route here can reach a secret even by
	// accident.
	system  config.SystemInfo
	storage *service.StorageConfigService
}

func NewSettingsHandler(
	settings *service.SettingsService,
	audit *service.AuditService,
	system config.SystemInfo,
	storage *service.StorageConfigService,
) *SettingsHandler {
	return &SettingsHandler{settings: settings, audit: audit, system: system, storage: storage}
}

// RegisterRoutes registers the admin settings routes. Mount behind an admin
// guard; nothing here is safe for non-administrators to see or change.
func (h *SettingsHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.Get)
	r.Put("/", h.Update)

	// Bootstrap configuration, redacted. Read-only because it has to be: the
	// database URL cannot be read from the database, and the JWT secret gates
	// the session of the administrator who would edit it.
	r.Get("/system", h.System)

	r.Route("/storage", func(r chi.Router) {
		r.Get("/", h.ListStorage)
		r.Post("/", h.CreateStorage)
		r.Put("/{id}", h.UpdateStorage)
		r.Put("/{id}/credentials", h.UpdateStorageCredentials)
	})
}

// Get returns the current settings.
func (h *SettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	Success(w, h.settings.Get())
}

// Update replaces the settings wholesale.
func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	// Start from the current values so a partial body only changes what it
	// names, rather than silently resetting omitted fields to their zero
	// value (which for a bool would mean turning a feature off).
	in := h.settings.Get()
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if err := h.settings.Save(r.Context(), in, user.ID); err != nil {
		// Validation failures are the caller's fault and safe to surface.
		BadRequest(w, err.Error())
		return
	}

	// Instance-scoped: no project, no resource.
	h.audit.Log(r.Context(), &service.AuditEntry{
		UserID:     &user.ID,
		ActorLabel: user.Email,
		Action:     "settings.update",
	})

	Success(w, h.settings.Get())
}

// System returns the bootstrap configuration, redacted.
//
// Everything here comes out of config.SystemInfo, which is where redaction
// lives; this route only serialises it. No handler assembles a system value
// itself, because that is how a field ends up shown in full six months from
// now.
func (h *SettingsHandler) System(w http.ResponseWriter, r *http.Request) {
	Success(w, h.system)
}

// ListStorage returns the configured storage locations. Never a credential:
// the view type has no field for one.
func (h *SettingsHandler) ListStorage(w http.ResponseWriter, r *http.Request) {
	locations, err := h.storage.List(r.Context())
	if err != nil {
		InternalError(w, "failed to load storage locations")
		return
	}
	Success(w, locations)
}

// CreateStorage adds a location, after the service has proved it works.
func (h *SettingsHandler) CreateStorage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	var in service.StorageLocationInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	view, err := h.storage.Create(r.Context(), in, actorFrom(user.ID, user.Email))
	if err != nil {
		// Every failure here is either the administrator's input or a store
		// that would not answer, and both are worth reading.
		BadRequest(w, err.Error())
		return
	}

	// The location itself is logged asynchronously; only credential changes
	// need the transactional record the service writes.
	h.audit.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       "storage.location.create",
		ResourceType: "storage_location",
		ResourceID:   view.ID,
	})

	Created(w, view)
}

// UpdateStorage edits a location. The service refuses the identity fields once
// the location holds data.
func (h *SettingsHandler) UpdateStorage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid storage location id")
		return
	}

	var in service.StorageLocationInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	view, err := h.storage.Update(r.Context(), id, in, actorFrom(user.ID, user.Email))
	if err != nil {
		storageError(w, err)
		return
	}

	h.audit.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       "storage.location.update",
		ResourceType: "storage_location",
		ResourceID:   view.ID,
	})

	Success(w, view)
}

// UpdateStorageCredentials stores a credential or switches the location back to
// external ones. The request body is the only place a secret appears, and it
// does not come back out: the reply says "configured" and nothing more.
func (h *SettingsHandler) UpdateStorageCredentials(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid storage location id")
		return
	}

	var in service.StorageLocationInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// The service writes the audit record for this one, in the same transaction
	// as the secret, because a dropped entry for a credential change is not
	// acceptable the way a dropped download entry is.
	view, err := h.storage.SetCredentials(r.Context(), id, in, actorFrom(user.ID, user.Email))
	if err != nil {
		storageError(w, err)
		return
	}

	Success(w, view)
}

func actorFrom(id uuid.UUID, label string) service.Actor {
	return service.Actor{UserID: &id, Label: label}
}

// storageError maps a service failure onto a status without leaking anything:
// the messages the service produces name locations and rules, never secrets.
func storageError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrStorageLocationNotFound) {
		NotFound(w, "storage location not found")
		return
	}
	BadRequest(w, err.Error())
}
