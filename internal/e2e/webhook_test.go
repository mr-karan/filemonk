package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func testEncryptionKey(letter string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(letter, 32)))
}

func withWebhooks(cfg *config.Config) {
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.AllowedRanges = []string{"127.0.0.0/8"}
	cfg.Settings.EncryptionKey = testEncryptionKey("a")
}

type webhookRequest struct {
	header http.Header
	body   []byte
}

// webhookReceiver records requests and answers with the set status.
type webhookReceiver struct {
	*httptest.Server
	mu       sync.Mutex
	status   int
	requests []webhookRequest
}

func newWebhookReceiver(t *testing.T) *webhookReceiver {
	t.Helper()
	receiver := &webhookReceiver{status: http.StatusOK}
	receiver.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receiver.mu.Lock()
		defer receiver.mu.Unlock()
		receiver.requests = append(receiver.requests, webhookRequest{header: r.Header.Clone(), body: body})
		if receiver.status >= 300 && receiver.status < 400 {
			w.Header().Set("Location", receiver.URL+"/elsewhere")
		}
		w.WriteHeader(receiver.status)
		_, _ = io.WriteString(w, "receiver-answer-text")
	}))
	t.Cleanup(receiver.Close)
	return receiver
}

func (r *webhookReceiver) answer(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

func (r *webhookReceiver) received() []webhookRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

type webhookFixture struct {
	*testutil.TestEnv
	owner    *model.User
	project  *model.Project
	token    string
	receiver *webhookReceiver
	log      *bytes.Buffer
	webhooks *service.WebhookService
}

func newWebhookFixture(t *testing.T) *webhookFixture {
	t.Helper()
	env := testutil.NewTestEnv(t, withWebhooks)
	owner := env.CreateUser("webhook-owner@example.test", "Webhook Owner", false)
	f := &webhookFixture{
		TestEnv: env, owner: owner, project: env.CreateProject(owner, "Webhooks", "webhooks"),
		token: env.GetToken(owner), receiver: newWebhookReceiver(t), log: &bytes.Buffer{},
	}
	f.webhooks = f.service(t, testEncryptionKey("a"), "")
	return f
}

func (f *webhookFixture) service(t *testing.T, key, previous string) *service.WebhookService {
	t.Helper()
	keys, err := service.NewEncryptionKeyring(key, previous)
	if err != nil {
		t.Fatal(err)
	}
	webhooks, err := service.NewWebhookService(repository.NewWebhookRepository(f.DB), keys,
		config.WebhooksConfig{Enabled: true, AllowedRanges: []string{"127.0.0.0/8"}},
		slog.New(slog.NewJSONHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	return webhooks
}

type createdWebhook struct {
	ID         uuid.UUID  `json:"id"`
	URL        string     `json:"url"`
	EventTypes []string   `json:"event_types"`
	Enabled    bool       `json:"enabled"`
	PausedAt   *time.Time `json:"paused_at"`
	Secret     string     `json:"secret"`

	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at"`
}

func decodeData[T any](t *testing.T, res *httptest.ResponseRecorder, status int) T {
	t.Helper()
	if res.Code != status {
		t.Fatalf("status = %d, want %d: %s", res.Code, status, res.Body)
	}
	var answer struct{ Data T }
	if err := json.Unmarshal(res.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.Data
}

func (f *webhookFixture) path(suffix string) string {
	return "/api/v1/projects/" + f.project.Slug + "/webhooks" + suffix
}

func (f *webhookFixture) create(t *testing.T, eventTypes ...string) createdWebhook {
	t.Helper()
	if len(eventTypes) == 0 {
		eventTypes = model.FileEventTypes
	}
	return decodeData[createdWebhook](t, f.Request(http.MethodPost, f.path(""), map[string]any{
		"url": f.receiver.URL + "/hook/path-credential", "event_types": eventTypes,
	}, f.token), http.StatusCreated)
}

func (f *webhookFixture) upload(t *testing.T, name string) {
	t.Helper()
	req := multipartObjectWrite(t, "/api/v1/projects/"+f.project.Slug+"/files", name, []byte("content"))
	req.Header.Set("Authorization", "Bearer "+f.token)
	f.AssertStatus(sendStorageRequest(f.TestEnv, req), http.StatusCreated)
}

func (f *webhookFixture) deliver(t *testing.T) int {
	t.Helper()
	sent, err := f.webhooks.Deliver(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return sent
}

func (f *webhookFixture) deliveries(t *testing.T, id uuid.UUID) []repository.WebhookDelivery {
	t.Helper()
	page := decodeData[struct {
		Data []repository.WebhookDelivery `json:"data"`
	}](t, f.Request(http.MethodGet, f.path("/"+id.String()+"/deliveries"), nil, f.token), http.StatusOK)
	return page.Data
}

func (f *webhookFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.DB.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// skipWaits makes everything that waits after a failure due now.
func (f *webhookFixture) skipWaits(t *testing.T) {
	t.Helper()
	f.exec(t, `UPDATE webhook_endpoints SET retry_at = NULL`)
	f.exec(t, `UPDATE webhook_deliveries SET next_attempt_at = now() WHERE status = 'waiting'`)
}

// runWebhookJob runs a registered job once and waits for it.
func runWebhookJob(t *testing.T, instance *app.Application, id string) {
	t.Helper()
	if err := instance.JobRunner.RunNow(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var failure *string
		err := instance.DB.Pool.QueryRow(t.Context(), `SELECT error FROM job_runs WHERE job_id = $1 AND finished_at IS NOT NULL`, id).Scan(&failure)
		if err == nil {
			if failure != nil {
				t.Fatalf("job %s failed: %s", id, *failure)
			}
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
}

func assertDelivery(t *testing.T, delivery repository.WebhookDelivery, status, reason string, attempts int32) {
	t.Helper()
	got := ""
	if delivery.Reason != nil {
		got = *delivery.Reason
	}
	if delivery.Status != status || got != reason || delivery.Attempts != attempts {
		t.Errorf("delivery is %s (%q) after %d attempts, want %s (%q) after %d", delivery.Status, got, delivery.Attempts, status, reason, attempts)
	}
}

func fileEventTypes(t *testing.T, env *testutil.TestEnv, known []uuid.UUID) (types []string, ids []uuid.UUID) {
	t.Helper()
	rows, err := env.DB.Pool.Query(t.Context(), `SELECT type, id FROM file_events WHERE id <> ALL($1) ORDER BY created_at`, known)
	if err != nil {
		t.Fatal(err)
	}
	var eventType string
	var id uuid.UUID
	if _, err := pgx.ForEachRow(rows, []any{&eventType, &id}, func() error {
		types, ids = append(types, eventType), append(ids, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return types, ids
}

func webhookForAuditedChanges(t *testing.T, env *testutil.TestEnv) {
	t.Helper()
	var ownerID uuid.UUID
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT owner_id FROM projects WHERE slug = 'audited-changes'`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	owner, err := env.UserRepo.GetByID(t.Context(), ownerID)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/audited-changes/webhooks", map[string]any{
		"url": "https://example.com/hook", "event_types": model.FileEventTypes,
	}, env.GetToken(owner)), http.StatusCreated)
}

func TestFileChangesWriteFileEvents(t *testing.T) {
	env := testutil.NewTestEnv(t, withWebhooks, func(cfg *config.Config) { cfg.Database.MaxConns = 1 })
	want := map[string][]string{
		"upload a file":                       {"file.uploaded"},
		"rename a file":                       {"file.renamed"},
		"move a file":                         {"file.moved"},
		"edit file metadata":                  nil,
		"rename and move a file":              {"file.moved"},
		"restore a version":                   {"file.version_created"},
		"delete a file":                       {"file.trashed"},
		"restore a file":                      {"file.restored"},
		"purge a file":                        {"file.purged"},
		"create a folder":                     {"folder.created"},
		"rename a folder":                     {"folder.renamed"},
		"move a folder":                       {"folder.moved"},
		"change folder retention":             nil,
		"rename and move a folder":            {"folder.moved"},
		"delete a folder":                     {"folder.trashed"},
		"restore a folder":                    {"folder.restored"},
		"purge a folder":                      {"folder.purged"},
		"resumable upload":                    {"file.uploaded"},
		"resumable upload over a file":        {"file.version_created"},
		"WebDAV PUT":                          {"file.uploaded"},
		"WebDAV PUT over a file":              {"file.version_created"},
		"WebDAV MKCOL":                        {"folder.created"},
		"WebDAV COPY":                         {"file.copied"},
		"WebDAV COPY over a file":             {"file.version_created"},
		"WebDAV COPY over a folder":           {"folder.trashed", "file.copied"},
		"WebDAV MOVE of a file":               {"file.renamed"},
		"WebDAV MOVE over a file":             {"file.trashed", "file.version_created"},
		"WebDAV MOVE of a file over a folder": {"folder.trashed", "file.renamed"},
		"WebDAV MOVE of a folder":             {"folder.renamed"},
		"WebDAV MOVE of a folder over a file": {"file.trashed", "folder.renamed"},
		"WebDAV DELETE of a file":             {"file.trashed"},
		"WebDAV DELETE of a folder":           {"folder.trashed"},
		"upload to a shared folder":           {"file.uploaded"},
		"create a folder in a shared folder":  {"folder.created"},
		"rename a shared file":                {"file.renamed"},
		"delete a shared file":                {"file.trashed"},
		"rename a folder in a shared folder":  {"folder.renamed"},
		"delete a folder in a shared folder":  {"folder.trashed"},
		"upload through a public link":        {"file.uploaded"},
	}
	changes := auditedChanges(t, env)
	webhookForAuditedChanges(t, env)
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			expected, ok := want[change.name]
			if !ok {
				t.Fatal("add the change's file events to this test")
			}
			req := change.prepare(t)
			_, known := fileEventTypes(t, env, []uuid.UUID{})
			if known == nil {
				known = []uuid.UUID{}
			}
			if res := sendAuditedChange(t, env, req); res.Code >= 300 {
				t.Fatalf("change failed: %d %s", res.Code, res.Body)
			}
			if got, _ := fileEventTypes(t, env, known); !slices.Equal(got, expected) {
				t.Errorf("file events = %v, want %v", got, expected)
			}
		})
	}

	rows, err := env.DB.Pool.Query(t.Context(), `SELECT ev::text FROM file_events ev`)
	if err != nil {
		t.Fatal(err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(event, "@") {
			t.Errorf("a file event holds an email address: %s", event)
		}
	}
}

func TestFailedChangesLeaveNoFileEvent(t *testing.T) {
	env := testutil.NewTestEnv(t, withWebhooks)
	changes := auditedChanges(t, env)
	webhookForAuditedChanges(t, env)
	if _, err := env.DB.Pool.Exec(t.Context(), `
		CREATE FUNCTION test_refuse_file_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure';
		END;
		$$`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := env.DB.Pool.Exec(context.Background(), `DROP FUNCTION test_refuse_file_event() CASCADE`); err != nil {
			t.Error(err)
		}
	}()
	for _, change := range changes {
		if change.name == "edit file metadata" || change.name == "change folder retention" {
			continue // these have no file event
		}
		t.Run(change.name, func(t *testing.T) {
			req := change.prepare(t)
			_, known := fileEventTypes(t, env, []uuid.UUID{})
			if known == nil {
				known = []uuid.UUID{}
			}
			before := changeableRows(t, env)
			if _, err := env.DB.Pool.Exec(t.Context(), `CREATE CONSTRAINT TRIGGER test_refuse_file_event AFTER INSERT ON file_events
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_refuse_file_event()`); err != nil {
				t.Fatal(err)
			}
			res := sendAuditedChange(t, env, req)
			if _, err := env.DB.Pool.Exec(t.Context(), `DROP TRIGGER test_refuse_file_event ON file_events`); err != nil {
				t.Fatal(err)
			}
			if res.Code < 500 {
				t.Errorf("status = %d, want a server error: %s", res.Code, res.Body)
			}
			if got, _ := fileEventTypes(t, env, known); len(got) != 0 {
				t.Errorf("the failed change left the events %v", got)
			}
			if !slices.Equal(changeableRows(t, env), before) {
				t.Error("the change survived without its event")
			}
		})
	}
}

func TestProjectWithoutWebhookWritesNoFileEvent(t *testing.T) {
	f := newWebhookFixture(t)
	count := func() (total int) {
		t.Helper()
		if err := f.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM file_events`).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return total
	}
	f.upload(t, "no-webhook.txt")
	if count() != 0 {
		t.Error("a project without a webhook wrote an event")
	}
	endpoint := f.create(t, model.EventFileTrashed)
	f.upload(t, "other-type.txt")
	if count() != 0 {
		t.Error("an event type nobody asked for wrote an event")
	}
	f.AssertStatus(f.Request(http.MethodPatch, f.path("/"+endpoint.ID.String()), map[string]any{"event_types": []string{"file.uploaded"}, "enabled": false}, f.token), http.StatusOK)
	f.upload(t, "off.txt")
	if count() != 0 {
		t.Error("a webhook that is off wrote an event")
	}
	f.AssertStatus(f.Request(http.MethodPatch, f.path("/"+endpoint.ID.String()), map[string]any{"enabled": true}, f.token), http.StatusOK)
	f.upload(t, "wanted.txt")
	if count() != 1 {
		t.Error("the upload wrote no event")
	}
}

func verifyWebhook(t *testing.T, request webhookRequest, secrets ...string) {
	t.Helper()
	var want []string
	for _, secret := range secrets {
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "%s.%s.%s", request.header.Get("webhook-id"), request.header.Get("webhook-timestamp"), request.body)
		want = append(want, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	if got := request.header.Get("webhook-signature"); got != strings.Join(want, " ") {
		t.Errorf("signature = %q, want %q", got, strings.Join(want, " "))
	}
}

func TestWebhookDelivery(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.receiver.answer(http.StatusInternalServerError)
	f.upload(t, "report.txt")

	if sent := f.deliver(t); sent != 0 {
		t.Errorf("a refused delivery counts as %d sent", sent)
	}
	assertDelivery(t, f.deliveries(t, endpoint.ID)[0], "waiting", "receiver answered with an error", 1)
	f.receiver.answer(http.StatusNoContent)
	f.skipWaits(t)
	if sent := f.deliver(t); sent != 1 {
		t.Errorf("%d deliveries sent, want 1", sent)
	}
	delivery := f.deliveries(t, endpoint.ID)[0]
	assertDelivery(t, delivery, "delivered", "", 2)
	if delivery.ResponseStatus == nil || *delivery.ResponseStatus != http.StatusNoContent {
		t.Errorf("response status = %v, want 204", delivery.ResponseStatus)
	}
	if f.deliver(t) != 0 {
		t.Error("a delivered event was sent again")
	}

	requests := f.receiver.received()
	if len(requests) != 2 {
		t.Fatalf("receiver got %d requests, want 2", len(requests))
	}
	for _, request := range requests {
		verifyWebhook(t, request, endpoint.Secret)
	}
	if !bytes.Equal(requests[0].body, requests[1].body) || requests[0].header.Get("webhook-id") != requests[1].header.Get("webhook-id") {
		t.Error("the retry changed the event")
	}
	var payload struct {
		Version   int
		ID, Type  string
		Timestamp time.Time
		Data      struct {
			Project  struct{ ID, Slug string }
			Actor    struct{ Type, ID, Name string }
			Resource struct {
				Type, ID, Name, Path string
				SizeBytes            int64  `json:"size_bytes"`
				RevisionID           string `json:"revision_id"`
			}
		}
	}
	if err := json.Unmarshal(requests[0].body, &payload); err != nil {
		t.Fatal(err)
	}
	resource := payload.Data.Resource
	if payload.Version != 1 || payload.Type != "file.uploaded" || payload.ID != requests[0].header.Get("webhook-id") || time.Since(payload.Timestamp) > time.Minute ||
		payload.Data.Project.Slug != f.project.Slug || payload.Data.Project.ID != f.project.ID.String() ||
		payload.Data.Actor.Type != "user" || payload.Data.Actor.ID != f.owner.ID.String() || payload.Data.Actor.Name != f.owner.Name ||
		resource.Type != "file" || resource.Name != "report.txt" || resource.Path != "/report.txt" || resource.SizeBytes != 7 ||
		resource.ID == "" || resource.RevisionID == "" {
		t.Errorf("unexpected body: %s", requests[0].body)
	}
	if bytes.Contains(requests[0].body, []byte("@")) {
		t.Errorf("the body holds an email address: %s", requests[0].body)
	}
}

func TestWebhookRedirectIsAFailure(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.receiver.answer(http.StatusFound)
	f.upload(t, "report.txt")
	f.deliver(t)
	assertDelivery(t, f.deliveries(t, endpoint.ID)[0], "waiting", "redirects are not followed", 1)
	if got := len(f.receiver.received()); got != 1 {
		t.Errorf("receiver got %d requests, want 1", got)
	}
}

func TestInterruptedWebhookDeliveryIsSentAgain(t *testing.T) {
	f := newWebhookFixture(t)
	arrived := make(chan struct{})
	stuck := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-r.Context().Done()
	}))
	defer stuck.Close()
	endpoint := f.create(t)
	f.exec(t, `UPDATE webhook_endpoints SET url = $1`, stuck.URL)
	f.upload(t, "report.txt")

	ctx, kill := context.WithCancel(t.Context())
	go func() {
		<-arrived
		kill()
	}()
	if _, err := f.webhooks.Deliver(ctx); err == nil {
		t.Error("the interrupted run reported success")
	}
	delivery := f.deliveries(t, endpoint.ID)[0]
	assertDelivery(t, delivery, "waiting", "", 1)
	if delivery.NextAttemptAt == nil || time.Until(*delivery.NextAttemptAt) > time.Minute {
		t.Errorf("next attempt at %v, want within a minute", delivery.NextAttemptAt)
	}

	// The restarted server has a new service. Nothing but the database is left.
	f.exec(t, `UPDATE webhook_endpoints SET url = $1`, f.receiver.URL)
	f.skipWaits(t)
	f.webhooks = f.service(t, testEncryptionKey("a"), "")
	if err := f.webhooks.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if sent := f.deliver(t); sent != 1 {
		t.Errorf("%d deliveries sent after the restart, want 1", sent)
	}
	assertDelivery(t, f.deliveries(t, endpoint.ID)[0], "delivered", "", 2)
}

func TestWebhookGivesUpAfterEightAttempts(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.receiver.answer(http.StatusBadGateway)
	f.upload(t, "report.txt")
	for range 10 {
		f.skipWaits(t)
		f.deliver(t)
	}
	if got := len(f.receiver.received()); got != 8 {
		t.Errorf("receiver got %d requests, want 8", got)
	}
	delivery := f.deliveries(t, endpoint.ID)[0]
	assertDelivery(t, delivery, "failed", "receiver answered with an error", 8)

	f.receiver.answer(http.StatusOK)
	retry := f.path("/" + endpoint.ID.String() + "/deliveries/" + delivery.ID.String() + "/retry")
	f.AssertStatus(f.Request(http.MethodPost, retry, nil, f.token), http.StatusNoContent)
	f.deliver(t)
	assertDelivery(t, f.deliveries(t, endpoint.ID)[0], "delivered", "", 1)
	f.AssertStatus(f.Request(http.MethodPost, retry, nil, f.token), http.StatusConflict)
	requests := f.receiver.received()
	if requests[0].header.Get("webhook-id") != requests[8].header.Get("webhook-id") {
		t.Error("the retry changed the event ID")
	}
}

func TestFailingWebhookWaitsAndPauses(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.receiver.answer(http.StatusServiceUnavailable)
	for i := range 3 {
		f.upload(t, fmt.Sprintf("file-%d.txt", i))
	}
	f.deliver(t)
	f.exec(t, `UPDATE webhook_deliveries SET next_attempt_at = now()`)
	f.deliver(t)
	if got := len(f.receiver.received()); got != 1 {
		t.Errorf("a failing receiver got %d requests, want 1 until its wait is over", got)
	}
	f.skipWaits(t)
	f.deliver(t)
	if got := len(f.receiver.received()); got != 2 {
		t.Errorf("the receiver got %d requests, want one test after its wait", got)
	}

	f.exec(t, `UPDATE webhook_endpoints SET failing_since = now() - interval '25 hours'`)
	f.skipWaits(t)
	f.deliver(t)
	if got := len(f.receiver.received()); got != 2 {
		t.Errorf("the paused webhook sent a request")
	}
	for _, delivery := range f.deliveries(t, endpoint.ID) {
		if delivery.Status != "not_sent" || *delivery.Reason != "endpoint paused" {
			t.Errorf("delivery is %s (%s), want not_sent (endpoint paused)", delivery.Status, *delivery.Reason)
		}
	}
	listed := decodeData[[]createdWebhook](t, f.Request(http.MethodGet, f.path(""), nil, f.token), http.StatusOK)
	if len(listed) != 1 || listed[0].PausedAt == nil || !listed[0].Enabled {
		t.Errorf("listed webhooks = %+v, want one that is paused", listed)
	}
	f.upload(t, "while-paused.txt")

	resume := f.path("/" + endpoint.ID.String() + "/resume")
	resumed := decodeData[createdWebhook](t, f.Request(http.MethodPost, resume, nil, f.token), http.StatusOK)
	if resumed.PausedAt != nil {
		t.Error("the resumed webhook is still paused")
	}
	f.AssertStatus(f.Request(http.MethodPost, resume, nil, f.token), http.StatusConflict)
	f.receiver.answer(http.StatusOK)
	f.upload(t, "after-resume.txt")
	if sent := f.deliver(t); sent != 1 {
		t.Errorf("%d deliveries sent after resuming, want only the new event", sent)
	}
	if body := f.receiver.received()[2].body; !bytes.Contains(body, []byte("after-resume.txt")) {
		t.Errorf("sent %s after resuming", body)
	}
}

func TestNewWebhookDeliveriesAndRetriesTakeTurns(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	for i := range 6 {
		f.upload(t, fmt.Sprintf("file-%d.txt", i))
	}
	repo := repository.NewWebhookRepository(f.DB)
	if _, err := repo.QueueEvents(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE webhook_deliveries SET attempts = 1 WHERE id IN (SELECT id FROM webhook_deliveries LIMIT 3)`)
	f.deliver(t)
	rows, err := f.DB.Pool.Query(t.Context(), `SELECT attempts FROM webhook_deliveries WHERE endpoint_id = $1 AND status = 'delivered' ORDER BY last_attempt_at`, endpoint.ID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 6 {
		t.Fatalf("%d deliveries sent, want 6", len(attempts))
	}
	for i := 1; i < len(attempts); i++ {
		if attempts[i] == attempts[i-1] {
			t.Fatalf("attempt numbers in sending order = %v, want new deliveries and retries in turn", attempts)
		}
	}
}

func TestWebhookQueueLimit(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.exec(t, `INSERT INTO file_events (id, project_id, type, resource_id, path)
		SELECT gen_random_uuid(), $1, 'file.uploaded', gen_random_uuid(), '/bulk-' || n FROM generate_series(1, 10003) n`, f.project.ID)
	repo := repository.NewWebhookRepository(f.DB)
	queue := func() {
		t.Helper()
		for {
			handled, err := repo.QueueEvents(t.Context(), 1000)
			if err != nil {
				t.Fatal(err)
			}
			if handled < 1000 {
				return
			}
		}
	}
	queue()
	f.upload(t, "one-more.txt")
	queue()
	var waiting, lines, skipped int
	if err := f.DB.Pool.QueryRow(t.Context(), `
		SELECT count(*) FILTER (WHERE status = 'waiting'), count(*) FILTER (WHERE status = 'not_sent' AND reason = 'queue full'), sum(skipped_count)
		FROM webhook_deliveries WHERE endpoint_id = $1`, endpoint.ID).Scan(&waiting, &lines, &skipped); err != nil {
		t.Fatal(err)
	}
	// The line is kept per day, so a run over midnight may write two.
	if waiting != 10_000 || lines < 1 || lines > 2 || skipped != 4 {
		t.Errorf("%d waiting, %d lines for %d events; want 10000 waiting and one line for 4 events", waiting, lines, skipped)
	}
}

func TestWebhookTurnedOff(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.receiver.answer(http.StatusServiceUnavailable)
	f.upload(t, "report.txt")
	f.deliver(t)
	patch := func(enabled bool) {
		t.Helper()
		f.AssertStatus(f.Request(http.MethodPatch, f.path("/"+endpoint.ID.String()), map[string]any{"enabled": enabled}, f.token), http.StatusOK)
	}
	patch(false)
	delivery := f.deliveries(t, endpoint.ID)[0]
	assertDelivery(t, delivery, "not_sent", "endpoint off", 1)
	f.AssertStatus(f.Request(http.MethodPost, f.path("/"+endpoint.ID.String()+"/deliveries/"+delivery.ID.String()+"/retry"), nil, f.token), http.StatusConflict)
	f.receiver.answer(http.StatusOK)
	patch(true)
	if sent := f.deliver(t); sent != 0 {
		t.Errorf("turning the webhook on sent %d old deliveries", sent)
	}
	f.upload(t, "after.txt")
	if sent := f.deliver(t); sent != 1 {
		t.Errorf("%d deliveries sent after turning the webhook on, want 1", sent)
	}
	f.AssertStatus(f.Request(http.MethodDelete, f.path("/"+endpoint.ID.String()), nil, f.token), http.StatusNoContent)
	var left int
	if err := f.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_deliveries`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d deliveries left after deleting the webhook, %v", left, err)
	}
}

func TestOldWebhookDeliveryIsNeverSent(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.exec(t, `UPDATE webhook_endpoints SET active_since = now() - interval '3 days'`)
	f.upload(t, "too-old.txt")
	f.exec(t, `UPDATE file_events SET created_at = now() - interval '25 hours'`)
	f.upload(t, "recent.txt")
	if sent := f.deliver(t); sent != 1 {
		t.Errorf("%d deliveries sent, want only the recent one", sent)
	}
	assertDelivery(t, f.deliveries(t, endpoint.ID)[1], "not_sent", "waited more than 24 hours", 0)
}

func TestWebhooksTurnedOffInTheConfig(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.upload(t, "queued.txt")
	f.receiver.answer(http.StatusServiceUnavailable)
	f.deliver(t)
	f.upload(t, "not-queued.txt")
	f.receiver.answer(http.StatusOK)

	restart := func(enabled bool) *app.Application {
		t.Helper()
		cfg, err := config.Defaults()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database.URL, cfg.Database.MaxConns = f.DatabaseURL, 3
		cfg.Server.BaseURL = "http://localhost:8080"
		cfg.Auth.JWTSecret = "test-secret-key-for-testing-only"
		cfg.Storage.Local.RootDir = f.StoragePath
		withWebhooks(cfg)
		cfg.Webhooks.Enabled = enabled
		logger := slog.New(slog.DiscardHandler)
		db, err := app.OpenDatabase(t.Context(), cfg.Database, logger)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := app.New(t.Context(), cfg, db, app.Options{Logger: logger, ManualJobs: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(instance.Close)
		return instance
	}

	off := restart(false)
	env := &testutil.TestEnv{Application: off, T: t}
	env.AssertStatus(env.Request(http.MethodGet, f.path(""), nil, f.token), http.StatusNotFound)
	if err := off.JobRunner.RunNow(t.Context(), "webhook_delivery"); err == nil {
		t.Error("the delivery job is registered while webhooks are off")
	}
	req := multipartObjectWrite(t, "/api/v1/projects/"+f.project.Slug+"/files", "while-off.txt", []byte("content"))
	req.Header.Set("Authorization", "Bearer "+f.token)
	env.AssertStatus(sendStorageRequest(env, req), http.StatusCreated)
	var events int
	if err := f.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM file_events`).Scan(&events); err != nil || events != 2 {
		t.Errorf("%d events, want no new one while webhooks are off: %v", events, err)
	}

	on := restart(true)
	before := len(f.receiver.received())
	f.exec(t, `UPDATE webhook_endpoints SET retry_at = NULL`)
	runWebhookJob(t, on, "webhook_delivery")
	if got := len(f.receiver.received()); got != before {
		t.Errorf("turning webhooks on again sent %d old events", got-before)
	}
	deliveries := f.deliveries(t, endpoint.ID)
	if len(deliveries) != 1 {
		t.Fatalf("%d deliveries, want 1", len(deliveries))
	}
	assertDelivery(t, deliveries[0], "not_sent", "webhooks off", 1)
}

func TestWebhookSecretReplacement(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	secretPath := f.path("/" + endpoint.ID.String() + "/secret")
	replaced := decodeData[createdWebhook](t, f.Request(http.MethodPost, secretPath, nil, f.token), http.StatusOK)
	if replaced.Secret == "" || replaced.Secret == endpoint.Secret {
		t.Fatal("the secret did not change")
	}
	if left := time.Until(*replaced.PreviousSecretExpiresAt); left < 23*time.Hour || left > 24*time.Hour {
		t.Errorf("the old secret signs for %s, want 24 hours", left)
	}
	f.upload(t, "both.txt")
	f.deliver(t)
	verifyWebhook(t, f.receiver.received()[0], replaced.Secret, endpoint.Secret)
}

func TestWebhookEncryptionKey(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.upload(t, "report.txt")

	f.webhooks = f.service(t, testEncryptionKey("b"), "")
	if err := f.webhooks.Prepare(t.Context()); err != nil {
		t.Fatalf("an unreadable secret stops the server: %v", err)
	}
	f.deliver(t)
	assertDelivery(t, f.deliveries(t, endpoint.ID)[0], "waiting", "signing secret cannot be read", 1)
	if got := len(f.receiver.received()); got != 0 {
		t.Fatalf("%d requests went out without a signature", got)
	}

	// The old key as the previous one re-seals the secret, so the new key is
	// enough from then on.
	if err := f.service(t, testEncryptionKey("b"), testEncryptionKey("a")).Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.skipWaits(t)
	if sent := f.deliver(t); sent != 1 {
		t.Fatalf("%d deliveries sent with the new key, want 1", sent)
	}
	verifyWebhook(t, f.receiver.received()[0], endpoint.Secret)
}

func TestWebhookNeedsAnEncryptionKey(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.Webhooks.Enabled = true })
	owner := env.CreateUser("no-key@example.test", "Owner", false)
	env.CreateProject(owner, "No key", "no-key")
	res := env.Request(http.MethodPost, "/api/v1/projects/no-key/webhooks", map[string]any{
		"url": "https://example.com/hook", "event_types": []string{"file.uploaded"},
	}, env.GetToken(owner))
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "settings.encryption_key") {
		t.Errorf("answer without a key = %d %s, want 409 naming the setting", res.Code, res.Body)
	}
}

func TestWebhookSecretIsShownOnce(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	item := f.path("/" + endpoint.ID.String())
	replaced := decodeData[createdWebhook](t, f.Request(http.MethodPost, item+"/secret", nil, f.token), http.StatusOK)

	f.upload(t, "first.txt")
	f.deliver(t)
	f.receiver.answer(http.StatusInternalServerError)
	f.upload(t, "second.txt")
	f.deliver(t)

	seen := map[string]string{}
	answer := func(name string, res *httptest.ResponseRecorder) {
		t.Helper()
		if res.Code >= 300 {
			t.Fatalf("%s failed: %d %s", name, res.Code, res.Body)
		}
		seen[name] = res.Body.String()
	}
	answer("the list", f.Request(http.MethodGet, f.path(""), nil, f.token))
	answer("the deliveries", f.Request(http.MethodGet, item+"/deliveries", nil, f.token))
	answer("an update", f.Request(http.MethodPatch, item, map[string]any{"url": f.receiver.URL + "/other/path-credential"}, f.token))
	f.exec(t, `UPDATE webhook_endpoints SET paused_at = now()`)
	answer("resuming", f.Request(http.MethodPost, item+"/resume", nil, f.token))
	if strings.Contains(seen["the deliveries"], "receiver-answer-text") {
		t.Error("the delivery list shows the receiver's answer")
	}
	f.AssertStatus(f.Request(http.MethodDelete, item, nil, f.token), http.StatusNoContent)

	rows, err := f.DB.Pool.Query(t.Context(), `SELECT a::text FROM audit_logs a WHERE resource_type = 'webhook'`)
	if err != nil {
		t.Fatal(err)
	}
	audit, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 5 {
		t.Errorf("%d audit events, want one each for create, replace, update, resume and delete", len(audit))
	}
	seen["the audit log"], seen["the server log"] = strings.Join(audit, "\n"), f.log.String()
	if !strings.Contains(seen["the server log"], "webhook delivery failed") {
		t.Fatal("the failed delivery was not logged")
	}
	for place, text := range seen {
		for _, secret := range []string{endpoint.Secret, replaced.Secret, "whsec_"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s shows a signing secret", place)
			}
		}
	}
	for _, place := range []string{"the audit log", "the server log"} {
		if strings.Contains(seen[place], "path-credential") {
			t.Errorf("%s shows more of the address than its host", place)
		}
	}
}

func TestWebhookChangesCommitTheirAuditEvent(t *testing.T) {
	f := newWebhookFixture(t)
	f.AuditService.Stop()
	endpoint := f.create(t)
	item := f.path("/" + endpoint.ID.String())
	f.receiver.answer(http.StatusInternalServerError)
	f.upload(t, "report.txt")
	f.deliver(t)
	f.exec(t, `UPDATE webhook_deliveries SET status = 'failed', next_attempt_at = NULL`)
	delivery := f.deliveries(t, endpoint.ID)[0]

	state := func() string {
		t.Helper()
		var rows string
		if err := f.DB.Pool.QueryRow(t.Context(), `SELECT concat((SELECT string_agg(e::text, E'\n' ORDER BY id) FROM webhook_endpoints e),
			(SELECT string_agg(d::text, E'\n' ORDER BY id) FROM webhook_deliveries d))`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	f.exec(t, `CREATE FUNCTION test_refuse_webhook_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure';
		END;
		$$`)
	defer func() {
		if _, err := f.DB.Pool.Exec(context.Background(), `DROP FUNCTION test_refuse_webhook_event() CASCADE`); err != nil {
			t.Error(err)
		}
	}()
	for _, change := range []struct {
		action, method, path string
		body                 any
		status               int
	}{
		{"webhook.create", http.MethodPost, f.path(""), map[string]any{"url": f.receiver.URL, "event_types": []string{"file.uploaded"}}, http.StatusCreated},
		{"webhook.retry", http.MethodPost, item + "/deliveries/" + delivery.ID.String() + "/retry", nil, http.StatusNoContent},
		{"webhook.update", http.MethodPatch, item, map[string]any{"enabled": false}, http.StatusOK},
		{"webhook.secret.replace", http.MethodPost, item + "/secret", nil, http.StatusOK},
		{"webhook.resume", http.MethodPost, item + "/resume", nil, http.StatusOK},
		{"webhook.delete", http.MethodDelete, item, nil, http.StatusNoContent},
	} {
		t.Run(change.action, func(t *testing.T) {
			if change.action == "webhook.resume" {
				f.exec(t, `UPDATE webhook_endpoints SET enabled = true, paused_at = now() WHERE id = $1`, endpoint.ID)
			}
			before, known := state(), auditIDs(t, f.TestEnv)
			f.exec(t, `CREATE TRIGGER test_refuse_webhook_event BEFORE INSERT ON audit_logs FOR EACH ROW EXECUTE FUNCTION test_refuse_webhook_event()`)
			res := f.Request(change.method, change.path, change.body, f.token)
			f.exec(t, `DROP TRIGGER test_refuse_webhook_event ON audit_logs`)
			if res.Code != http.StatusInternalServerError || strings.Contains(res.Body.String(), "whsec_") {
				t.Errorf("without its audit event the change answered %d %s", res.Code, res.Body)
			}
			if state() != before {
				t.Error("the change survived without its audit event")
			}
			f.AssertStatus(f.Request(change.method, change.path, change.body, f.token), change.status)
			if got := auditActionsSince(t, f.TestEnv, known); !slices.Equal(got, []model.AuditAction{model.AuditAction(change.action)}) {
				t.Errorf("audit events = %v, want %s", got, change.action)
			}
		})
	}
}

func TestWebhookRoutesCheckAccess(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t)
	f.upload(t, "report.txt")
	f.deliver(t)
	delivery := f.deliveries(t, endpoint.ID)[0]
	editor := f.CreateUser("webhook-editor@example.test", "Editor", false)
	f.AddMember(f.project.ID, editor.ID, model.RoleEditor)
	stranger := f.CreateUser("webhook-stranger@example.test", "Stranger", false)
	f.CreateProject(stranger, "Other", "other-webhooks")

	item := "/" + endpoint.ID.String()
	body := map[string]any{"url": f.receiver.URL, "event_types": []string{"file.uploaded"}}
	for _, route := range []struct {
		method, path string
		hasID        bool
	}{
		{http.MethodGet, "", false},
		{http.MethodPost, "", false},
		{http.MethodPatch, item, true},
		{http.MethodDelete, item, true},
		{http.MethodPost, item + "/secret", true},
		{http.MethodPost, item + "/resume", true},
		{http.MethodGet, item + "/deliveries", true},
		{http.MethodPost, item + "/deliveries/" + delivery.ID.String() + "/retry", true},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			if res := f.Request(route.method, f.path(route.path), body, f.GetToken(editor)); res.Code != http.StatusForbidden {
				t.Errorf("an editor got %d, want 403", res.Code)
			}
			if res := f.Request(route.method, f.path(route.path), body, f.GetToken(stranger)); res.Code != http.StatusNotFound && res.Code != http.StatusForbidden {
				t.Errorf("someone outside the project got %d", res.Code)
			}
			if !route.hasID {
				return
			}
			res := f.Request(route.method, "/api/v1/projects/other-webhooks/webhooks"+route.path, body, f.GetToken(stranger))
			if res.Code != http.StatusNotFound || !strings.Contains(res.Body.String(), "webhook not found") {
				t.Errorf("another project's webhook answered %d %s, want 404", res.Code, res.Body)
			}
		})
	}
	listed := decodeData[[]createdWebhook](t, f.Request(http.MethodGet, f.path(""), nil, f.token), http.StatusOK)
	if len(listed) != 1 || !listed[0].Enabled || listed[0].URL != endpoint.URL {
		t.Errorf("the refused requests changed the webhook: %+v", listed)
	}
}

func TestPersonalWorkspaceHasNoWebhooks(t *testing.T) {
	env := testutil.NewTestEnv(t, withWebhooks)
	admin := env.CreateUser("workspace-admin@example.test", "Admin", true)
	owner := env.CreateUser("workspace-owner@example.test", "Owner", false)
	saveWorkspaceSettings(t, env, env.GetToken(admin), map[string]any{"personal_workspaces_enabled": true})
	workspace := openWorkspace(t, env, env.GetToken(owner))
	res := env.Request(http.MethodPost, "/api/v1/projects/"+workspace.Slug+"/webhooks", map[string]any{
		"url": "https://example.com/hook", "event_types": []string{"file.uploaded"},
	}, env.GetToken(owner))
	env.AssertStatus(res, http.StatusForbidden)
}

func TestWebhookInput(t *testing.T) {
	f := newWebhookFixture(t)
	for name, body := range map[string]map[string]any{
		"no event types":     {"url": "https://example.com"},
		"empty event types":  {"url": "https://example.com", "event_types": []string{}},
		"unknown event type": {"url": "https://example.com", "event_types": []string{"file.expired"}},
		"no address":         {"event_types": []string{"file.uploaded"}},
		"private address":    {"url": "https://10.0.0.1/", "event_types": []string{"file.uploaded"}},
	} {
		if res := f.Request(http.MethodPost, f.path(""), body, f.token); res.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s, want 400", name, res.Code, res.Body)
		}
	}
	for range repository.MaxWebhookEndpoints {
		f.create(t)
	}
	res := f.Request(http.MethodPost, f.path(""), map[string]any{"url": f.receiver.URL, "event_types": []string{"file.uploaded"}}, f.token)
	f.AssertStatus(res, http.StatusConflict)
}

func TestWebhookCleanup(t *testing.T) {
	f := newWebhookFixture(t)
	f.create(t)
	for _, name := range []string{"old.txt", "recent.txt"} {
		f.upload(t, name)
	}
	f.deliver(t)
	f.exec(t, `UPDATE webhook_deliveries SET created_at = now() - interval '31 days'
		WHERE event_id = (SELECT id FROM file_events WHERE path = '/old.txt')`)
	f.upload(t, "not-queued.txt")
	runWebhookJob(t, f.Application, "webhook_cleanup")
	rows, err := f.DB.Pool.Query(t.Context(), `SELECT path FROM file_events ORDER BY path`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []string{"/not-queued.txt", "/recent.txt"}) {
		t.Errorf("events left = %v", left)
	}
}

func TestWebhookMigration(t *testing.T) {
	connStr := freshDatabase(t)
	migrations, err := migrate.New("file://../database/migrations", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = migrations.Close() }()
	conn, err := pgx.Connect(t.Context(), connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	check := func(when string, present bool) {
		t.Helper()
		var version, tables, permissions int
		var roles []string
		if err := conn.QueryRow(t.Context(), `SELECT (SELECT version FROM schema_migrations),
			(SELECT count(*) FROM information_schema.tables WHERE table_name IN ('file_events', 'webhook_endpoints', 'webhook_deliveries')),
			(SELECT count(*) FROM rbac_permissions WHERE slug = 'webhook.manage'),
			(SELECT COALESCE(array_agg(rr.scope || ':' || rr.slug), '{}') FROM rbac_roles rr
			 JOIN rbac_role_permissions rrp ON rrp.role_id = rr.id JOIN rbac_permissions rp ON rp.id = rrp.permission_id
			 WHERE rp.slug = 'webhook.manage')`).Scan(&version, &tables, &permissions, &roles); err != nil {
			t.Fatal(err)
		}
		wantVersion, wantTables, wantPermissions, wantRoles := 9, 0, 0, []string{}
		if present {
			wantVersion, wantTables, wantPermissions, wantRoles = 10, 3, 1, []string{"project:admin"}
		}
		if version != wantVersion || tables != wantTables || permissions != wantPermissions || !slices.Equal(roles, wantRoles) {
			t.Errorf("%s: version %d, %d tables, %d permissions for roles %v", when, version, tables, permissions, roles)
		}
	}
	upgrade := func() {
		t.Helper()
		if err := migrations.Migrate(10); err != nil {
			t.Fatal(err)
		}
	}
	upgrade()
	check("after the upgrade", true)

	// The server cannot migrate down, so an operator does it by hand.
	down, err := os.ReadFile("../database/migrations/000010_webhooks.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), string(down)); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE schema_migrations SET version = 9`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check("after the rollback", false)
	upgrade()
	check("after upgrading again", true)
}
