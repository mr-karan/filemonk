package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// WebhookHandler manages a project's webhooks. Its routes load the project and
// check webhook.manage first.
type WebhookHandler struct {
	repo     *repository.WebhookRepository
	webhooks *service.WebhookService
}

func NewWebhookHandler(repo *repository.WebhookRepository, webhooks *service.WebhookService) *WebhookHandler {
	return &WebhookHandler{repo: repo, webhooks: webhooks}
}

func (h *WebhookHandler) RegisterRoutes(r chi.Router) {
	r.Use(h.requireEnabled)
	r.Get("/", h.List)
	r.Post("/", h.Create)
	r.Patch("/{id}", h.Update)
	r.Delete("/{id}", h.Delete)
	r.Post("/{id}/secret", h.ReplaceSecret)
	r.Post("/{id}/resume", h.Resume)
	r.Get("/{id}/deliveries", h.Deliveries)
	r.Post("/{id}/deliveries/{delivery_id}/retry", h.Retry)
}

func (h *WebhookHandler) requireEnabled(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.webhooks.Enabled() {
			httpx.Fail(w, http.StatusNotFound, "webhooks_disabled", "webhooks are turned off on this server", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// webhookWithSecret is the only answer that holds a signing secret.
type webhookWithSecret struct {
	repository.WebhookEndpoint
	Secret                  string     `json:"secret"`
	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at,omitempty"`
}

func (h *WebhookHandler) List(w http.ResponseWriter, r *http.Request) {
	endpoints, err := h.repo.List(r.Context(), middleware.GetProjectFromContext(r.Context()).ID)
	if err != nil {
		InternalError(w, "failed to list webhooks")
		return
	}
	List(w, endpoints, nil)
}

type CreateWebhookRequest struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
}

func (h *WebhookHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req CreateWebhookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	endpoint, secret, err := h.webhooks.Create(r.Context(), project.ID, req.URL, req.EventTypes, webhookAudit(r, model.AuditWebhookCreate))
	if err != nil {
		webhookError(w, err, "failed to create the webhook")
		return
	}
	Created(w, webhookWithSecret{WebhookEndpoint: endpoint, Secret: secret})
}

type UpdateWebhookRequest struct {
	URL        *string  `json:"url"`
	EventTypes []string `json:"event_types"`
	Enabled    *bool    `json:"enabled"`
}

func (h *WebhookHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	var req UpdateWebhookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if req.URL == nil && req.EventTypes == nil && req.Enabled == nil {
		BadRequest(w, "nothing to change")
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	endpoint, err := h.webhooks.Update(r.Context(), project.ID, id, repository.WebhookChanges(req), func(change repository.WebhookChange) *model.AuditLog {
		entry := webhookAudit(r, model.AuditWebhookUpdate)(change.After)
		before, after := change.Before, change.After
		if before.URL != after.URL {
			// The rest of the address can hold a credential.
			entry.Metadata["url_changed"] = true
			entry.Metadata["old_host"], entry.Metadata["new_host"] = service.WebhookHost(before.URL), service.WebhookHost(after.URL)
		}
		entry.Metadata["old_event_types"], entry.Metadata["new_event_types"] = strings.Join(before.EventTypes, ", "), strings.Join(after.EventTypes, ", ")
		entry.Metadata["old_enabled"], entry.Metadata["new_enabled"] = before.Enabled, after.Enabled
		return entry
	})
	if err != nil {
		webhookError(w, err, "failed to update the webhook")
		return
	}
	Success(w, endpoint)
}

func (h *WebhookHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	if err := h.repo.Delete(r.Context(), project.ID, id, webhookAudit(r, model.AuditWebhookDelete)); err != nil {
		webhookError(w, err, "failed to delete the webhook")
		return
	}
	NoContent(w)
}

func (h *WebhookHandler) ReplaceSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	endpoint, secret, previousUntil, err := h.webhooks.ReplaceSecret(r.Context(), project.ID, id, webhookAudit(r, model.AuditWebhookSecretReplace))
	if err != nil {
		webhookError(w, err, "failed to replace the webhook secret")
		return
	}
	answer := webhookWithSecret{WebhookEndpoint: endpoint, Secret: secret}
	if !previousUntil.IsZero() {
		answer.PreviousSecretExpiresAt = &previousUntil
	}
	Success(w, answer)
}

func (h *WebhookHandler) Resume(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	endpoint, err := h.repo.Resume(r.Context(), project.ID, id, webhookAudit(r, model.AuditWebhookResume))
	if err != nil {
		webhookError(w, err, "failed to resume the webhook")
		return
	}
	Success(w, endpoint)
}

func (h *WebhookHandler) Deliveries(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	deliveries, total, err := h.repo.Deliveries(r.Context(), project.ID, id, limit, offset)
	if err != nil {
		webhookError(w, err, "failed to list webhook deliveries")
		return
	}
	List(w, deliveries, &Page{Total: total, Limit: limit, Offset: offset})
}

func (h *WebhookHandler) Retry(w http.ResponseWriter, r *http.Request) {
	id, ok := webhookID(w, r)
	if !ok {
		return
	}
	deliveryID, err := uuid.Parse(chi.URLParam(r, "delivery_id"))
	if err != nil {
		BadRequest(w, "invalid delivery ID")
		return
	}
	project := middleware.GetProjectFromContext(r.Context())
	err = h.repo.RetryDelivery(r.Context(), project.ID, id, deliveryID, func(retry repository.WebhookRetry) *model.AuditLog {
		entry := webhookAudit(r, model.AuditWebhookRetry)(retry.Endpoint)
		entry.Metadata["delivery_id"], entry.Metadata["event_type"], entry.Metadata["file_name"] = deliveryID, retry.EventType, path.Base(retry.Path)
		return entry
	})
	if err != nil {
		webhookError(w, err, "failed to retry the webhook delivery")
		return
	}
	NoContent(w)
}

func webhookID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid webhook ID")
		return uuid.Nil, false
	}
	return id, true
}

func webhookAudit(r *http.Request, action model.AuditAction) repository.AuditEvent[repository.WebhookEndpoint] {
	project, facts := middleware.GetProjectFromContext(r.Context()), middleware.RequestFacts(r.Context())
	return func(endpoint repository.WebhookEndpoint) *model.AuditLog {
		return service.NewAuditLog(facts, service.AuditEntry{
			Action: action, ResourceType: "webhook", ResourceID: endpoint.ID, ProjectID: project.ID,
			UserID: facts.UserID, Metadata: model.JSONB{"name": service.WebhookHost(endpoint.URL)},
		})
	}
}

func webhookError(w http.ResponseWriter, err error, fallback string) {
	var input *service.WebhookInputError
	switch {
	case errors.As(err, &input):
		BadRequest(w, input.Error())
	case errors.Is(err, repository.ErrWebhookNotFound):
		NotFound(w, "webhook")
	case errors.Is(err, repository.ErrWebhookDeliveryNotFound):
		NotFound(w, "delivery")
	case errors.Is(err, service.ErrWebhookNoEncryptionKey):
		Conflict(w, "this server has no encryption key to store the signing secret with; set settings.encryption_key first")
	case errors.Is(err, repository.ErrWebhookLimit):
		Conflict(w, "a project can have at most 5 webhooks")
	case errors.Is(err, repository.ErrWebhookNotPaused):
		Conflict(w, "the webhook is not paused")
	case errors.Is(err, repository.ErrWebhookInactive):
		Conflict(w, "the webhook is off or paused")
	case errors.Is(err, repository.ErrWebhookQueueFull):
		Conflict(w, "too many deliveries are waiting; try again later")
	case errors.Is(err, repository.ErrWebhookDeliveryNotDone):
		Conflict(w, "only a failed or unsent delivery can be retried")
	default:
		InternalError(w, fallback)
	}
}
