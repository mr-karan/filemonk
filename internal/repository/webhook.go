package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

const (
	MaxWebhookEndpoints = 5
	maxWebhookQueue     = 10_000
)

var (
	ErrWebhookNotFound         = errors.New("webhook not found")
	ErrWebhookLimit            = errors.New("project has the most webhooks allowed")
	ErrWebhookNotPaused        = errors.New("webhook is not paused")
	ErrWebhookInactive         = errors.New("webhook is off or paused")
	ErrWebhookQueueFull        = errors.New("webhook queue is full")
	ErrWebhookDeliveryNotFound = errors.New("webhook delivery not found")
	ErrWebhookDeliveryNotDone  = errors.New("webhook delivery is waiting or was delivered")
)

type WebhookEndpoint struct {
	ID         uuid.UUID  `json:"id"`
	URL        string     `json:"url"`
	EventTypes []string   `json:"event_types"`
	Enabled    bool       `json:"enabled"`
	PausedAt   *time.Time `json:"paused_at"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`

	Secret SealedSecret `json:"-"`
}

// WebhookDelivery is one line of an endpoint's history. A line without an
// event counts the events that a full queue left out that day.
type WebhookDelivery struct {
	ID             uuid.UUID  `json:"id"`
	EventID        *uuid.UUID `json:"event_id"`
	EventType      *string    `json:"event_type"`
	Path           *string    `json:"path"`
	Status         string     `json:"status"`
	Reason         *string    `json:"reason"`
	ResponseStatus *int32     `json:"response_status"`
	Attempts       int32      `json:"attempts"`
	SkippedCount   int32      `json:"skipped_count"`
	CreatedAt      time.Time  `json:"created_at"`
	LastAttemptAt  *time.Time `json:"last_attempt_at"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
}

type WebhookRepository struct{ db *DB }

func NewWebhookRepository(db *DB) *WebhookRepository { return &WebhookRepository{db: db} }

func (r *WebhookRepository) List(ctx context.Context, projectID uuid.UUID) ([]WebhookEndpoint, error) {
	rows, err := r.db.Queries.ListWebhookEndpoints(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing webhooks: %w", err)
	}
	endpoints := make([]WebhookEndpoint, 0, len(rows))
	for _, row := range rows {
		endpoints = append(endpoints, webhookEndpointToModel(row))
	}
	return endpoints, nil
}

func (r *WebhookRepository) Create(ctx context.Context, projectID uuid.UUID, endpoint WebhookEndpoint, audit AuditEvent[WebhookEndpoint]) (WebhookEndpoint, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (WebhookEndpoint, error) {
		count, err := m.q.CountWebhookEndpoints(ctx, projectID)
		if err != nil {
			return endpoint, fmt.Errorf("counting webhooks: %w", err)
		}
		if count >= MaxWebhookEndpoints {
			return endpoint, ErrWebhookLimit
		}
		row, err := m.q.CreateWebhookEndpoint(ctx, sqlc.CreateWebhookEndpointParams{
			ID: endpoint.ID, ProjectID: projectID, Url: endpoint.URL, EventTypes: endpoint.EventTypes,
			FormatVersion: int32(endpoint.Secret.FormatVersion), KeyID: endpoint.Secret.KeyID,
			Nonce: endpoint.Secret.Nonce, Ciphertext: endpoint.Secret.Ciphertext,
		})
		if err != nil {
			return endpoint, fmt.Errorf("creating webhook: %w", err)
		}
		created := webhookEndpointToModel(row)
		return created, audit.record(ctx, m.q, created)
	})
}

type WebhookChange struct {
	Before, After WebhookEndpoint
}

type WebhookChanges struct {
	URL        *string
	EventTypes []string
	Enabled    *bool
}

func (r *WebhookRepository) Update(ctx context.Context, projectID, id uuid.UUID, changes WebhookChanges, audit AuditEvent[WebhookChange]) (WebhookEndpoint, error) {
	change, err := changeWithEvent(ctx, r.db, audit, func(q *sqlc.Queries) (WebhookChange, error) {
		before, err := lockWebhookEndpoint(ctx, q, projectID, id)
		if err != nil {
			return WebhookChange{}, err
		}
		next := before
		if changes.URL != nil {
			next.URL = *changes.URL
		}
		if changes.EventTypes != nil {
			next.EventTypes = changes.EventTypes
		}
		if changes.Enabled != nil {
			next.Enabled = *changes.Enabled
		}
		switched := next.Enabled != before.Enabled
		if switched && !next.Enabled {
			if err := cancelWebhookDeliveries(ctx, q, id, "endpoint off"); err != nil {
				return WebhookChange{}, err
			}
		}
		after, err := updateWebhookEndpoint(ctx, q, next, switched, switched || next.URL != before.URL)
		return WebhookChange{Before: before, After: after}, err
	})
	return change.After, err
}

// Resume starts a paused endpoint with the events that happen from now on.
func (r *WebhookRepository) Resume(ctx context.Context, projectID, id uuid.UUID, audit AuditEvent[WebhookEndpoint]) (WebhookEndpoint, error) {
	return changeWithEvent(ctx, r.db, audit, func(q *sqlc.Queries) (WebhookEndpoint, error) {
		endpoint, err := lockWebhookEndpoint(ctx, q, projectID, id)
		if err != nil {
			return endpoint, err
		}
		if endpoint.PausedAt == nil {
			return endpoint, ErrWebhookNotPaused
		}
		return updateWebhookEndpoint(ctx, q, endpoint, true, true)
	})
}

func (r *WebhookRepository) Delete(ctx context.Context, projectID, id uuid.UUID, audit AuditEvent[WebhookEndpoint]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(q *sqlc.Queries) (WebhookEndpoint, error) {
		endpoint, err := lockWebhookEndpoint(ctx, q, projectID, id)
		if err != nil {
			return endpoint, err
		}
		if err := q.DeleteWebhookEndpoint(ctx, id); err != nil {
			return endpoint, fmt.Errorf("deleting webhook: %w", err)
		}
		return endpoint, nil
	})
	return err
}

// ReplaceSecret calls next with the endpoint locked, so two replacements at
// once cannot both keep the same previous secret.
func (r *WebhookRepository) ReplaceSecret(ctx context.Context, projectID, id uuid.UUID, next func(WebhookEndpoint) (*SealedSecret, error), audit AuditEvent[WebhookEndpoint]) (WebhookEndpoint, error) {
	return changeWithEvent(ctx, r.db, audit, func(q *sqlc.Queries) (WebhookEndpoint, error) {
		endpoint, err := lockWebhookEndpoint(ctx, q, projectID, id)
		if err != nil {
			return endpoint, err
		}
		secret, err := next(endpoint)
		if err != nil {
			return endpoint, err
		}
		row, err := q.SetWebhookSecret(ctx, sqlc.SetWebhookSecretParams{
			ID: id, FormatVersion: int32(secret.FormatVersion), KeyID: secret.KeyID, Nonce: secret.Nonce, Ciphertext: secret.Ciphertext,
		})
		if err != nil {
			return endpoint, fmt.Errorf("replacing webhook secret: %w", err)
		}
		return webhookEndpointToModel(row), nil
	})
}

func (r *WebhookRepository) Deliveries(ctx context.Context, projectID, id uuid.UUID, limit, offset int) ([]WebhookDelivery, int, error) {
	found, err := r.db.Queries.WebhookEndpointExists(ctx, sqlc.WebhookEndpointExistsParams{ID: id, ProjectID: projectID})
	if err != nil {
		return nil, 0, fmt.Errorf("finding webhook: %w", err)
	}
	if !found {
		return nil, 0, ErrWebhookNotFound
	}
	total, err := r.db.Queries.CountWebhookDeliveries(ctx, id)
	if err != nil {
		return nil, 0, fmt.Errorf("counting webhook deliveries: %w", err)
	}
	rows, err := r.db.Queries.ListWebhookDeliveries(ctx, sqlc.ListWebhookDeliveriesParams{EndpointID: id, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("listing webhook deliveries: %w", err)
	}
	deliveries := make([]WebhookDelivery, 0, len(rows))
	for _, row := range rows {
		deliveries = append(deliveries, WebhookDelivery{
			ID: row.ID, EventID: NullableToUUIDPtr(row.EventID), EventType: row.EventType, Path: row.Path,
			Status: row.Status, Reason: row.Reason, ResponseStatus: row.ResponseStatus, Attempts: row.Attempts,
			SkippedCount: row.SkippedCount, CreatedAt: row.CreatedAt,
			LastAttemptAt: TimestamptzToTimePtr(row.LastAttemptAt), NextAttemptAt: TimestamptzToTimePtr(row.NextAttemptAt),
		})
	}
	return deliveries, int(total), nil
}

type WebhookRetry struct {
	Endpoint  WebhookEndpoint
	EventType string
	Path      string
}

// RetryDelivery queues a delivery again with all its attempts. The endpoint
// stops waiting after its last failure, so the retry goes out on the next run.
func (r *WebhookRepository) RetryDelivery(ctx context.Context, projectID, id, deliveryID uuid.UUID, audit AuditEvent[WebhookRetry]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(q *sqlc.Queries) (WebhookRetry, error) {
		endpoint, err := lockWebhookEndpoint(ctx, q, projectID, id)
		if err != nil {
			return WebhookRetry{}, err
		}
		delivery, err := q.LockWebhookDelivery(ctx, sqlc.LockWebhookDeliveryParams{ID: deliveryID, EndpointID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return WebhookRetry{}, ErrWebhookDeliveryNotFound
		}
		if err != nil {
			return WebhookRetry{}, fmt.Errorf("locking webhook delivery: %w", err)
		}
		if delivery.Status != "failed" && delivery.Status != "not_sent" {
			return WebhookRetry{}, ErrWebhookDeliveryNotDone
		}
		if !endpoint.Enabled || endpoint.PausedAt != nil {
			return WebhookRetry{}, ErrWebhookInactive
		}
		waiting, err := q.CountWaitingWebhookDeliveries(ctx, id)
		if err != nil {
			return WebhookRetry{}, fmt.Errorf("counting waiting webhook deliveries: %w", err)
		}
		if waiting >= maxWebhookQueue {
			return WebhookRetry{}, ErrWebhookQueueFull
		}
		if err := q.RetryWebhookDelivery(ctx, deliveryID); err != nil {
			return WebhookRetry{}, fmt.Errorf("retrying webhook delivery: %w", err)
		}
		if err := q.SkipWebhookEndpointWait(ctx, id); err != nil {
			return WebhookRetry{}, fmt.Errorf("ending webhook wait: %w", err)
		}
		return WebhookRetry{Endpoint: endpoint, EventType: delivery.EventType, Path: delivery.Path}, nil
	})
	return err
}

// StopAll leaves nothing to send, so turning webhooks on again starts empty.
func (r *WebhookRepository) StopAll(ctx context.Context) error {
	return r.inTx(ctx, func(q *sqlc.Queries) error {
		if err := q.CancelAllWebhookDeliveries(ctx, "webhooks off"); err != nil {
			return fmt.Errorf("cancelling webhook deliveries: %w", err)
		}
		if err := q.SkipQueuedFileEvents(ctx); err != nil {
			return fmt.Errorf("skipping file events: %w", err)
		}
		return nil
	})
}

// PauseFailing pauses every endpoint without a success for the given time.
func (r *WebhookRepository) PauseFailing(ctx context.Context, after time.Duration) error {
	return r.inTx(ctx, func(q *sqlc.Queries) error {
		ids, err := q.PauseFailingWebhookEndpoints(ctx, interval(after))
		if err != nil {
			return fmt.Errorf("pausing webhooks: %w", err)
		}
		for _, id := range ids {
			if err := cancelWebhookDeliveries(ctx, q, id, "endpoint paused"); err != nil {
				return err
			}
		}
		return nil
	})
}

// QueueEvents turns up to limit new events into deliveries and returns how
// many events it handled.
func (r *WebhookRepository) QueueEvents(ctx context.Context, limit int) (int, error) {
	var handled int
	err := r.inTx(ctx, func(q *sqlc.Queries) error {
		events, err := q.ListUnqueuedFileEvents(ctx, int32(limit))
		if err != nil {
			return fmt.Errorf("listing new file events: %w", err)
		}
		if len(events) == 0 {
			return nil
		}
		handled = len(events)
		eventIDs, projectIDs := make([]uuid.UUID, 0, len(events)), make([]uuid.UUID, 0, len(events))
		for _, event := range events {
			eventIDs, projectIDs = append(eventIDs, event.ID), append(projectIDs, event.ProjectID)
		}
		// Locked, so turning an endpoint off waits and then cancels what this adds.
		endpointIDs, err := q.LockWebhookEndpointsForQueueing(ctx, projectIDs)
		if err != nil {
			return fmt.Errorf("locking webhooks: %w", err)
		}
		if err := q.QueueWebhookDeliveries(ctx, sqlc.QueueWebhookDeliveriesParams{
			EventIds: eventIDs, EndpointIds: endpointIDs, MaxWaiting: maxWebhookQueue, FullReason: "queue full",
		}); err != nil {
			return fmt.Errorf("queueing webhook deliveries: %w", err)
		}
		return nil
	})
	return handled, err
}

func (r *WebhookRepository) DueEndpoints(ctx context.Context) ([]uuid.UUID, error) {
	ids, err := r.db.Queries.ListDueWebhookEndpoints(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing due webhooks: %w", err)
	}
	return ids, nil
}

// ExpireDeliveries gives up on an endpoint's deliveries first due longer ago
// than maxAge.
func (r *WebhookRepository) ExpireDeliveries(ctx context.Context, id uuid.UUID, maxAge time.Duration) error {
	return r.inTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.LockWebhookEndpointByID(ctx, id); err != nil {
			return fmt.Errorf("locking webhook: %w", err)
		}
		if err := q.ExpireWebhookDeliveries(ctx, sqlc.ExpireWebhookDeliveriesParams{
			EndpointID: id, MaxAge: interval(maxAge), Reason: "waited more than 24 hours",
		}); err != nil {
			return fmt.Errorf("expiring webhook deliveries: %w", err)
		}
		return nil
	})
}

// ClaimedWebhookDelivery holds what one request needs, read just before it.
type ClaimedWebhookDelivery struct {
	ID          uuid.UUID
	Attempts    int
	EndpointID  uuid.UUID
	URL         string
	Failures    int
	Secret      SealedSecret
	ProjectSlug string
	Event       sqlc.FileEvent
}

// Claim returns nil when nothing is due or the endpoint may not be used. A
// claimed delivery with no recorded result is due again after the claim ends.
func (r *WebhookRepository) Claim(ctx context.Context, id uuid.UUID, preferRetry bool, maxAge, claim time.Duration) (*ClaimedWebhookDelivery, error) {
	row, err := r.db.Queries.ClaimWebhookDelivery(ctx, sqlc.ClaimWebhookDeliveryParams{
		EndpointID: id, PreferRetry: preferRetry, MaxAge: interval(maxAge), Claim: interval(claim),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claiming webhook delivery: %w", err)
	}
	return &ClaimedWebhookDelivery{
		ID: row.ID, Attempts: int(row.Attempts), EndpointID: row.EndpointID, URL: row.Url, Failures: int(row.Failures),
		Secret:      SealedSecret{FormatVersion: int(row.FormatVersion), KeyID: row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext},
		ProjectSlug: row.ProjectSlug, Event: row.FileEvent,
	}, nil
}

func (r *WebhookRepository) RecordDelivered(ctx context.Context, delivery *ClaimedWebhookDelivery, status int) error {
	return r.inTx(ctx, func(q *sqlc.Queries) error {
		if err := q.ClearWebhookEndpointFailures(ctx, delivery.EndpointID); err != nil {
			return fmt.Errorf("clearing webhook failures: %w", err)
		}
		if err := q.RecordWebhookDelivered(ctx, sqlc.RecordWebhookDeliveredParams{
			ID: delivery.ID, Attempts: int32(delivery.Attempts), ResponseStatus: responseStatus(status),
		}); err != nil {
			return fmt.Errorf("recording webhook delivery: %w", err)
		}
		return nil
	})
}

type WebhookFailure struct {
	Status       int // 0 when nothing answered
	Reason       string
	Final        bool
	RetryIn      time.Duration
	EndpointWait time.Duration
}

func (r *WebhookRepository) RecordFailure(ctx context.Context, delivery *ClaimedWebhookDelivery, failure WebhookFailure) error {
	return r.inTx(ctx, func(q *sqlc.Queries) error {
		if err := q.RecordWebhookEndpointFailure(ctx, sqlc.RecordWebhookEndpointFailureParams{ID: delivery.EndpointID, Wait: interval(failure.EndpointWait)}); err != nil {
			return fmt.Errorf("recording webhook failure: %w", err)
		}
		if err := q.RecordWebhookDeliveryFailure(ctx, sqlc.RecordWebhookDeliveryFailureParams{
			ID: delivery.ID, Attempts: int32(delivery.Attempts), Final: failure.Final, Reason: failure.Reason,
			ResponseStatus: responseStatus(failure.Status), Wait: interval(failure.RetryIn),
		}); err != nil {
			return fmt.Errorf("recording webhook delivery failure: %w", err)
		}
		return nil
	})
}

// Cleanup removes old history, then events nothing refers to any more.
func (r *WebhookRepository) Cleanup(ctx context.Context, maxAge time.Duration) (int, error) {
	deliveries, err := r.db.Queries.DeleteOldWebhookDeliveries(ctx, interval(maxAge))
	if err != nil {
		return 0, fmt.Errorf("deleting old webhook deliveries: %w", err)
	}
	events, err := r.db.Queries.DeleteHandledFileEvents(ctx)
	if err != nil {
		return int(deliveries), fmt.Errorf("deleting handled file events: %w", err)
	}
	return int(deliveries + events), nil
}

// ResealSecrets replaces every secret not sealed under keyID with what reseal
// returns. It skips an endpoint when reseal returns nil.
func (r *WebhookRepository) ResealSecrets(ctx context.Context, keyID string, reseal func(id uuid.UUID, old *SealedSecret) *SealedSecret) error {
	rows, err := r.db.Queries.ListWebhookSecretsToReseal(ctx, keyID)
	if err != nil {
		return fmt.Errorf("listing webhook secrets: %w", err)
	}
	for _, row := range rows {
		next := reseal(row.ID, &SealedSecret{FormatVersion: int(row.FormatVersion), KeyID: row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext})
		if next == nil {
			continue
		}
		if err := r.db.Queries.ReplaceWebhookSecretEnvelope(ctx, sqlc.ReplaceWebhookSecretEnvelopeParams{
			ID: row.ID, FormatVersion: int32(next.FormatVersion), KeyID: next.KeyID, Nonce: next.Nonce, Ciphertext: next.Ciphertext,
			OldNonce: row.Nonce, OldCiphertext: row.Ciphertext,
		}); err != nil {
			return fmt.Errorf("re-sealing webhook secret: %w", err)
		}
	}
	return nil
}

func (r *WebhookRepository) inTx(ctx context.Context, change func(*sqlc.Queries) error) error {
	_, err := changeWithEvent(ctx, r.db, nil, func(q *sqlc.Queries) (struct{}, error) { return struct{}{}, change(q) })
	return err
}

func lockWebhookEndpoint(ctx context.Context, q *sqlc.Queries, projectID, id uuid.UUID) (WebhookEndpoint, error) {
	row, err := q.LockWebhookEndpoint(ctx, sqlc.LockWebhookEndpointParams{ID: id, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return WebhookEndpoint{}, ErrWebhookNotFound
	}
	if err != nil {
		return WebhookEndpoint{}, fmt.Errorf("locking webhook: %w", err)
	}
	return webhookEndpointToModel(row), nil
}

func updateWebhookEndpoint(ctx context.Context, q *sqlc.Queries, next WebhookEndpoint, restart, resetBackoff bool) (WebhookEndpoint, error) {
	row, err := q.UpdateWebhookEndpoint(ctx, sqlc.UpdateWebhookEndpointParams{
		ID: next.ID, Url: next.URL, EventTypes: next.EventTypes, Enabled: next.Enabled, Restart: restart, ResetBackoff: resetBackoff,
	})
	if err != nil {
		return next, fmt.Errorf("updating webhook: %w", err)
	}
	return webhookEndpointToModel(row), nil
}

func cancelWebhookDeliveries(ctx context.Context, q *sqlc.Queries, id uuid.UUID, reason string) error {
	if err := q.CancelWebhookDeliveries(ctx, sqlc.CancelWebhookDeliveriesParams{EndpointID: id, Reason: reason}); err != nil {
		return fmt.Errorf("cancelling webhook deliveries: %w", err)
	}
	return nil
}

func webhookEndpointToModel(row sqlc.WebhookEndpoint) WebhookEndpoint {
	return WebhookEndpoint{
		ID: row.ID, URL: row.Url, EventTypes: row.EventTypes, Enabled: row.Enabled, PausedAt: TimestamptzToTimePtr(row.PausedAt),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		Secret: SealedSecret{FormatVersion: int(row.FormatVersion), KeyID: row.KeyID, Nonce: row.Nonce, Ciphertext: row.Ciphertext},
	}
}

func responseStatus(status int) *int32 {
	if status == 0 {
		return nil
	}
	value := int32(status)
	return &value
}
