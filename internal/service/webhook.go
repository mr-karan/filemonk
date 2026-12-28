package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

const (
	webhookSecretPrefix   = "whsec_"
	webhookSecretBytes    = 32
	webhookSecretOverlap  = 24 * time.Hour
	webhookPauseAfter     = 24 * time.Hour
	webhookMaxAge         = 24 * time.Hour
	webhookHistory        = 30 * 24 * time.Hour
	webhookParallel       = 10
	webhookEventBatch     = 1000
	webhookRunTime        = 50 * time.Second
	webhookUnreadable     = "signing secret cannot be read"
	webhookPayloadVersion = 1
	// Longer than one request can take, so only a dead worker's claim runs out.
	webhookClaim = time.Minute
)

// The waits after each failed attempt of one delivery. The last attempt has none.
var webhookRetryWaits = []time.Duration{
	time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 8 * time.Hour,
}

// The waits of the whole endpoint after failures in a row. The last one repeats.
var webhookEndpointWaits = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour}

var ErrWebhookNoEncryptionKey = errors.New("webhook secrets need settings.encryption_key")

// WebhookInputError is a refusal the caller can fix.
type WebhookInputError struct{ err error }

func (e *WebhookInputError) Error() string { return e.err.Error() }

// webhookSecrets is the plaintext inside an endpoint's envelope.
type webhookSecrets struct {
	Current       string    `json:"current"`
	Previous      string    `json:"previous,omitempty"`
	PreviousUntil time.Time `json:"previous_until,omitzero"`
}

var (
	_ fmt.Stringer   = webhookSecrets{}
	_ fmt.GoStringer = webhookSecrets{}
	_ slog.LogValuer = webhookSecrets{}
)

func (s webhookSecrets) String() string       { return "webhookSecrets{redacted}" }
func (s webhookSecrets) GoString() string     { return "service.webhookSecrets{redacted}" }
func (s webhookSecrets) LogValue() slog.Value { return slog.StringValue("redacted") }

type WebhookService struct {
	repo    *repository.WebhookRepository
	keys    *EncryptionKeyring
	enabled bool
	network webhookNetwork
	http    *http.Client
	https   *http.Client
	logger  *slog.Logger
}

func NewWebhookService(repo *repository.WebhookRepository, keys *EncryptionKeyring, cfg config.WebhooksConfig, logger *slog.Logger) (*WebhookService, error) {
	network, err := newWebhookNetwork(cfg.AllowedRanges)
	if err != nil {
		return nil, err
	}
	return &WebhookService{
		repo: repo, keys: keys, enabled: cfg.Enabled, network: network,
		http: network.Client("http", nil, webhookTimeout), https: network.Client("https", nil, webhookTimeout),
		logger: logger.With("component", "webhooks"),
	}, nil
}

func (s *WebhookService) Enabled() bool { return s.enabled }

// CanSign reports whether the server has a key to store signing secrets with.
func (s *WebhookService) CanSign() bool { return s.keys.CanEncrypt() }

// Prepare runs at startup. It re-seals secrets under a new encryption key and,
// with webhooks off, cancels whatever was still waiting.
func (s *WebhookService) Prepare(ctx context.Context) error {
	if s.keys.CanEncrypt() {
		err := s.repo.ResealSecrets(ctx, s.keys.current.id, func(id uuid.UUID, old *repository.SealedSecret) *repository.SealedSecret {
			plaintext, err := s.keys.open(old, webhookAAD(id))
			if err != nil {
				s.logger.Error("could not read a webhook's signing secret; its deliveries fail until the secret is replaced", "webhook_id", id, "error", err)
				return nil
			}
			next, err := s.keys.seal(plaintext, webhookAAD(id))
			if err != nil {
				s.logger.Error("could not re-seal a webhook's signing secret", "webhook_id", id, "error", err)
				return nil
			}
			return next
		})
		if err != nil {
			return err
		}
	}
	if s.enabled {
		return nil
	}
	return s.repo.StopAll(ctx)
}

func (s *WebhookService) Create(ctx context.Context, projectID uuid.UUID, target string, eventTypes []string, audit repository.AuditEvent[repository.WebhookEndpoint]) (repository.WebhookEndpoint, string, error) {
	eventTypes, err := s.checkInput(&target, eventTypes)
	if err != nil {
		return repository.WebhookEndpoint{}, "", err
	}
	if len(eventTypes) == 0 {
		return repository.WebhookEndpoint{}, "", &WebhookInputError{errors.New("choose at least one event type")}
	}
	endpoint := repository.WebhookEndpoint{ID: repository.NewUUID(), URL: target, EventTypes: eventTypes}
	secrets := webhookSecrets{Current: newWebhookSecret()}
	sealed, err := s.seal(endpoint.ID, secrets)
	if err != nil {
		return repository.WebhookEndpoint{}, "", err
	}
	endpoint.Secret = *sealed
	created, err := s.repo.Create(ctx, projectID, endpoint, audit)
	return created, secrets.Current, err
}

func (s *WebhookService) Update(ctx context.Context, projectID, id uuid.UUID, changes repository.WebhookChanges, audit repository.AuditEvent[repository.WebhookChange]) (repository.WebhookEndpoint, error) {
	var err error
	if changes.EventTypes, err = s.checkInput(changes.URL, changes.EventTypes); err != nil {
		return repository.WebhookEndpoint{}, err
	}
	return s.repo.Update(ctx, projectID, id, changes, audit)
}

// ReplaceSecret returns the new secret and until when the old one also signs.
// That time is zero if the old secret could not be read.
func (s *WebhookService) ReplaceSecret(ctx context.Context, projectID, id uuid.UUID, audit repository.AuditEvent[repository.WebhookEndpoint]) (repository.WebhookEndpoint, string, time.Time, error) {
	secrets := webhookSecrets{Current: newWebhookSecret()}
	endpoint, err := s.repo.ReplaceSecret(ctx, projectID, id, func(endpoint repository.WebhookEndpoint) (*repository.SealedSecret, error) {
		if old, err := s.open(id, &endpoint.Secret); err == nil {
			secrets.Previous, secrets.PreviousUntil = old.Current, time.Now().UTC().Add(webhookSecretOverlap)
		}
		return s.seal(id, secrets)
	}, audit)
	return endpoint, secrets.Current, secrets.PreviousUntil, err
}

// checkInput accepts missing values, which an update leaves unchanged.
func (s *WebhookService) checkInput(target *string, eventTypes []string) ([]string, error) {
	if target != nil {
		if err := s.network.checkURL(*target); err != nil {
			return nil, &WebhookInputError{err}
		}
	}
	if eventTypes == nil {
		return nil, nil
	}
	if len(eventTypes) == 0 {
		return nil, &WebhookInputError{errors.New("choose at least one event type")}
	}
	for _, eventType := range eventTypes {
		if !slices.Contains(model.FileEventTypes, eventType) {
			return nil, &WebhookInputError{errors.New("unknown event type")}
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(eventTypes))), nil
}

// WebhookHost is all that logs and audit events may show of an address, whose
// path can hold a credential.
func WebhookHost(target string) string {
	parsed, err := url.Parse(target)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func newWebhookSecret() string {
	raw := make([]byte, webhookSecretBytes)
	_, _ = rand.Read(raw)
	return webhookSecretPrefix + base64.StdEncoding.EncodeToString(raw)
}

func webhookAAD(id uuid.UUID) []byte {
	aad, _ := json.Marshal([]string{"filemonk/webhook/v1", id.String()})
	return aad
}

func (s *WebhookService) seal(id uuid.UUID, secrets webhookSecrets) (*repository.SealedSecret, error) {
	if !s.keys.CanEncrypt() {
		return nil, ErrWebhookNoEncryptionKey
	}
	plaintext, err := json.Marshal(secrets)
	if err != nil {
		return nil, errors.New("encoding webhook secret")
	}
	return s.keys.seal(plaintext, webhookAAD(id))
}

func (s *WebhookService) open(id uuid.UUID, sealed *repository.SealedSecret) (webhookSecrets, error) {
	var secrets webhookSecrets
	plaintext, err := s.keys.open(sealed, webhookAAD(id))
	if err != nil {
		return secrets, err
	}
	if err := json.Unmarshal(plaintext, &secrets); err != nil || secrets.Current == "" {
		return webhookSecrets{}, errors.New("stored webhook secret is damaged")
	}
	return secrets, nil
}

// Deliver runs once a minute. It returns how many requests succeeded.
func (s *WebhookService) Deliver(ctx context.Context) (int, error) {
	stopAt := time.Now().Add(webhookRunTime)
	if err := s.repo.PauseFailing(ctx, webhookPauseAfter); err != nil {
		return 0, err
	}
	for {
		handled, err := s.repo.QueueEvents(ctx, webhookEventBatch)
		if err != nil {
			return 0, err
		}
		if handled < webhookEventBatch || time.Now().After(stopAt) {
			break
		}
	}
	endpoints, err := s.repo.DueEndpoints(ctx)
	if err != nil {
		return 0, err
	}
	var delivered atomic.Int64
	var group errgroup.Group
	group.SetLimit(webhookParallel)
	for _, id := range endpoints {
		group.Go(func() error { return s.deliverTo(ctx, id, stopAt, &delivered) })
	}
	err = group.Wait()
	return int(delivered.Load()), err
}

// deliverTo sends to one endpoint until nothing is due, one request fails or
// the run is over.
func (s *WebhookService) deliverTo(ctx context.Context, id uuid.UUID, stopAt time.Time, delivered *atomic.Int64) error {
	if !time.Now().Before(stopAt) {
		return nil
	}
	if err := s.repo.ExpireDeliveries(ctx, id, webhookMaxAge); err != nil {
		return err
	}
	// New deliveries and retries take turns. A failing endpoint gets one
	// request a run, so which kind goes first is left to chance.
	for retry := mathrand.N(2) == 1; time.Now().Before(stopAt); retry = !retry {
		delivery, err := s.repo.Claim(ctx, id, retry, webhookMaxAge, webhookClaim)
		if err != nil || delivery == nil {
			return err
		}
		status, reason := s.send(ctx, delivery)
		if ctx.Err() != nil {
			// Nothing is recorded, so the delivery is due again after its claim.
			return ctx.Err()
		}
		if reason != "" {
			return s.recordFailure(ctx, delivery, status, reason)
		}
		if err := s.repo.RecordDelivered(ctx, delivery, status); err != nil {
			return err
		}
		delivered.Add(1)
	}
	return nil
}

func (s *WebhookService) recordFailure(ctx context.Context, delivery *repository.ClaimedWebhookDelivery, status int, reason string) error {
	s.logger.Warn("webhook delivery failed", "webhook_id", delivery.EndpointID, "event_id", delivery.Event.ID,
		"host", WebhookHost(delivery.URL), "attempt", delivery.Attempts, "status", status, "reason", reason)
	failure := repository.WebhookFailure{
		Status: status, Reason: reason, Final: delivery.Attempts > len(webhookRetryWaits),
		EndpointWait: webhookEndpointWaits[min(delivery.Failures, len(webhookEndpointWaits)-1)],
	}
	if !failure.Final {
		failure.RetryIn = webhookRetryWaits[delivery.Attempts-1]
	}
	return s.repo.RecordFailure(ctx, delivery, failure)
}

// send returns the answer's status, if there was one, and why the delivery
// failed. The reason is empty for a success.
func (s *WebhookService) send(ctx context.Context, delivery *repository.ClaimedWebhookDelivery) (int, string) {
	secrets, err := s.open(delivery.EndpointID, &delivery.Secret)
	if err != nil {
		return 0, webhookUnreadable
	}
	body, err := webhookBody(delivery)
	if err != nil {
		return 0, "event could not be encoded"
	}
	now := time.Now()
	signature, err := secrets.sign(delivery.Event.ID, now, body)
	if err != nil {
		return 0, webhookUnreadable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.URL, bytes.NewReader(body))
	if err != nil {
		return 0, "address is not valid"
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "FileMonk-Webhooks")
	request.Header.Set("webhook-id", delivery.Event.ID.String())
	request.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	request.Header.Set("webhook-signature", signature)

	client := s.https
	if request.URL.Scheme != "https" {
		client = s.http
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, webhookFailureReason(err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, webhookAnswerLimit))
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return response.StatusCode, ""
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return response.StatusCode, "redirects are not followed"
	default:
		return response.StatusCode, "receiver answered with an error"
	}
}

// sign follows https://www.standardwebhooks.com. During a replacement it
// returns one signature for each secret.
func (s webhookSecrets) sign(id uuid.UUID, now time.Time, body []byte) (string, error) {
	secrets := []string{s.Current}
	if s.Previous != "" && now.Before(s.PreviousUntil) {
		secrets = append(secrets, s.Previous)
	}
	signatures := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, webhookSecretPrefix))
		if err != nil || len(key) == 0 {
			return "", errors.New("stored webhook secret is damaged")
		}
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "%s.%d.", id, now.Unix())
		_, _ = mac.Write(body)
		signatures = append(signatures, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(signatures, " "), nil
}

type webhookPayload struct {
	Version   int                `json:"version"`
	ID        uuid.UUID          `json:"id"`
	Type      string             `json:"type"`
	Timestamp time.Time          `json:"timestamp"`
	Data      webhookPayloadData `json:"data"`
}

type webhookPayloadData struct {
	Project  webhookProject  `json:"project"`
	Actor    webhookActor    `json:"actor"`
	Resource webhookResource `json:"resource"`
}

type webhookProject struct {
	ID   uuid.UUID `json:"id"`
	Slug string    `json:"slug"`
}

type webhookActor struct {
	Type string     `json:"type"`
	ID   *uuid.UUID `json:"id,omitempty"`
	Name *string    `json:"name,omitempty"`
}

type webhookResource struct {
	Type       string     `json:"type"`
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Path       string     `json:"path"`
	FromPath   *string    `json:"from_path,omitempty"`
	SizeBytes  *int64     `json:"size_bytes,omitempty"`
	RevisionID *uuid.UUID `json:"revision_id,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

func webhookBody(delivery *repository.ClaimedWebhookDelivery) ([]byte, error) {
	event := delivery.Event
	kind, _, _ := strings.Cut(event.Type, ".")
	actor := webhookActor{Type: "share_link"}
	if id := repository.NullableToUUIDPtr(event.ActorID); id != nil {
		actor = webhookActor{Type: "user", ID: id, Name: event.ActorName}
	}
	expiresAt := repository.TimestamptzToTimePtr(event.ExpiresAt)
	if expiresAt != nil {
		*expiresAt = expiresAt.UTC()
	}
	return json.Marshal(webhookPayload{
		Version: webhookPayloadVersion, ID: event.ID, Type: event.Type, Timestamp: event.CreatedAt.UTC(),
		Data: webhookPayloadData{
			Project: webhookProject{ID: event.ProjectID, Slug: delivery.ProjectSlug},
			Actor:   actor,
			Resource: webhookResource{
				Type: kind, ID: event.ResourceID, Name: path.Base(event.Path), Path: event.Path, FromPath: event.FromPath,
				SizeBytes: event.SizeBytes, RevisionID: repository.NullableToUUIDPtr(event.RevisionID), ExpiresAt: expiresAt,
			},
		},
	})
}

// Cleanup removes deliveries older than 30 days and events nothing needs.
func (s *WebhookService) Cleanup(ctx context.Context) (int, error) {
	return s.repo.Cleanup(ctx, webhookHistory)
}
