package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// SettingsHandler exposes administrator-editable runtime settings, the
// read-only bootstrap configuration behind them, and the storage locations.
type SettingsHandler struct {
	settings  *service.SettingsService
	audit     *service.AuditService
	system    service.SystemInfo
	storage   *service.StorageConfigService
	providers []auth.ProviderInfo
	fileTTL   *repository.FileTTLBackfill
	jobRunner *jobs.Runner
}

func NewSettingsHandler(
	settings *service.SettingsService,
	audit *service.AuditService,
	system service.SystemInfo,
	storage *service.StorageConfigService,
	providers []auth.ProviderInfo,
	fileTTL *repository.FileTTLBackfill,
	jobRunner *jobs.Runner,
) *SettingsHandler {
	return &SettingsHandler{
		settings:  settings,
		audit:     audit,
		system:    system,
		storage:   storage,
		providers: providers,
		fileTTL:   fileTTL,
		jobRunner: jobRunner,
	}
}

// RegisterRoutes must be mounted behind an administrator guard.
func (h *SettingsHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.Get)
	r.Put("/", h.Update)
	r.Get("/file-ttl-backfill", h.PreviewFileTTL)
	r.Post("/file-ttl-backfill", h.ApplyFileTTL)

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

func (h *SettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	Success(w, h.settings.Get())
}

func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	// A partial body leaves omitted settings alone.
	before := h.settings.Get()
	in := before
	in.AllowedFileExtensions = slices.Clone(before.AllowedFileExtensions)
	in.AllowedEmailDomains = slices.Clone(before.AllowedEmailDomains)
	in.RegistrationEmailDomains = slices.Clone(before.RegistrationEmailDomains)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if before.PasswordLoginEnabled && !in.PasswordLoginEnabled {
		if len(h.providers) == 0 {
			BadRequest(w, "configure an identity provider before turning password sign-in off")
			return
		}
		if !auth.UsableIdentity(user.OIDCIssuer, h.providers) {
			BadRequest(w, "sign in through a configured identity provider once before turning password sign-in off")
			return
		}
	}

	// With passwords off, SSO is the only way in, and SSO checks the allowlist
	// on every sign-in. An allowlist that excludes the administrator saving it
	// would lock them out on their next sign-in.
	if len(h.providers) > 0 && !in.PasswordLoginEnabled && len(in.AllowedEmailDomains) > 0 &&
		!service.EmailDomainIn(user.Email, in.AllowedEmailDomains) {
		BadRequest(w, "with password sign-in off, the email domain allowlist must include your own domain")
		return
	}

	if err := h.settings.Save(r.Context(), in, user.ID); err != nil {
		BadRequest(w, err.Error())
		return
	}

	after := h.settings.Get()
	metadata := model.JSONB{"name": "Instance settings"}
	previousFields, previousErr := before.Fields()
	currentFields, currentErr := after.Fields()
	if err := errors.Join(previousErr, currentErr); err != nil {
		slog.WarnContext(r.Context(), "failed to compare audit settings", "error", err)
	} else {
		changed := make([]string, 0)
		for key, value := range currentFields {
			if !bytes.Equal(value, previousFields[key]) {
				changed = append(changed, key)
			}
		}
		slices.Sort(changed)
		metadata["changed_settings"] = changed
	}
	h.audit.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       model.AuditSettingsUpdate,
		ResourceType: "settings",
		Metadata:     metadata,
	})

	Success(w, after)
}

func (h *SettingsHandler) PreviewFileTTL(w http.ResponseWriter, r *http.Request) {
	settings := h.settings.Get()
	impact, err := h.fileTTL.Preview(r.Context(), settings.MaxTTLDays, settings.FileTTLCap(true))
	if err != nil {
		slog.ErrorContext(r.Context(), "failed to preview file lifetime update", "error", err)
		InternalError(w, "failed to preview file lifetime update")
		return
	}
	Success(w, map[string]any{
		"max_ttl_days": settings.MaxTTLDays, "personal_max_ttl_days": settings.PersonalMaxTTLDays, "projects": impact,
	})
}

func (h *SettingsHandler) ApplyFileTTL(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in struct {
		MaxTTLDays         int `json:"max_ttl_days"`
		PersonalMaxTTLDays int `json:"personal_max_ttl_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	settings := h.settings.Get()
	if settings.FileTTLCap(true) == 0 {
		BadRequest(w, "set a maximum file lifetime before applying it")
		return
	}
	if in.MaxTTLDays != settings.MaxTTLDays || in.PersonalMaxTTLDays != settings.PersonalMaxTTLDays {
		Conflict(w, "the maximum file lifetime changed. Refresh the preview and try again.")
		return
	}
	if err := h.fileTTL.Queue(ctx, settings.MaxTTLDays, settings.FileTTLCap(true), middleware.RequestFacts(ctx)); err != nil {
		if errors.Is(err, repository.ErrFileTTLBackfillUnavailable) {
			Conflict(w, err.Error())
			return
		}
		slog.ErrorContext(ctx, "failed to queue file lifetime update", "error", err)
		InternalError(w, "failed to queue file lifetime update")
		return
	}
	if err := h.jobRunner.RunNow(ctx, repository.FileTTLBackfillJobID); err != nil {
		slog.WarnContext(ctx, "file lifetime update will run on the next schedule", "error", err)
	}
	JSON(w, http.StatusAccepted, Response{Data: map[string]string{"job_id": repository.FileTTLBackfillJobID}})
}

// System exposes only the bootstrap configuration redacted by service.SystemInfo.
func (h *SettingsHandler) System(w http.ResponseWriter, r *http.Request) {
	Success(w, h.system)
}

// ListStorage returns storage locations with credentials omitted.
func (h *SettingsHandler) ListStorage(w http.ResponseWriter, r *http.Request) {
	locations, err := h.storage.List(r.Context())
	if err != nil {
		InternalError(w, "failed to load storage locations")
		return
	}
	Success(w, locations)
}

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

	facts := middleware.RequestFacts(r.Context())
	view, err := h.storage.Create(r.Context(), in, facts)
	if err != nil {
		BadRequest(w, err.Error())
		return
	}

	// The location itself is logged asynchronously; only credential changes
	// need the transactional record the service writes.
	h.audit.Log(facts, service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       model.AuditStorageLocationCreate,
		ResourceType: "storage_location",
		ResourceID:   view.ID,
		Metadata:     model.JSONB{"name": view.Name, "type": view.Type},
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

	view, err := h.storage.Update(r.Context(), id, in)
	if err != nil {
		storageError(w, err)
		return
	}

	h.audit.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       model.AuditStorageLocationUpdate,
		ResourceType: "storage_location",
		ResourceID:   view.ID,
		Metadata:     model.JSONB{"name": view.Name, "type": view.Type},
	})

	Success(w, view)
}

// UpdateStorageCredentials accepts secrets only in the request and returns whether
// credentials are configured.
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
	view, err := h.storage.SetCredentials(r.Context(), id, in, middleware.RequestFacts(r.Context()))
	if err != nil {
		storageError(w, err)
		return
	}

	Success(w, view)
}

func storageError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrStorageLocationNotFound) {
		NotFound(w, "storage location not found")
		return
	}
	BadRequest(w, err.Error())
}
