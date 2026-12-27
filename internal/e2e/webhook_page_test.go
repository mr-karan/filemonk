package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func (f *webhookFixture) page(suffix string) *httptest.ResponseRecorder {
	return workspaceSession(f.TestEnv, "/p/"+f.project.Slug+"/webhooks"+suffix, f.token)
}

func TestWebhookPagesCheckAccess(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := "/" + f.create(t).ID.String()
	admin := f.CreateUser("page-admin@example.test", "Admin", false)
	f.AddMember(f.project.ID, admin.ID, model.RoleAdmin)
	editor := f.CreateUser("page-editor@example.test", "Editor", false)
	f.AddMember(f.project.ID, editor.ID, model.RoleEditor)
	stranger := f.CreateUser("page-stranger@example.test", "Stranger", false)
	instanceAdmin := f.CreateUser("page-instance@example.test", "Instance", true)

	role := createRole(t, f.TestEnv, f.GetToken(instanceAdmin), map[string]any{
		"slug": "webhooks-only", "scope": "project", "display_name": "Webhooks only", "permissions": []string{"project.read", "webhook.manage"},
	})
	integrator := f.CreateUser("page-integrator@example.test", "Integrator", false)
	f.exec(t, `INSERT INTO project_members (project_id, user_id, role_id) VALUES ($1, $2, $3)`, f.project.ID, integrator.ID, role.ID)

	for _, tc := range []struct {
		name  string
		user  *model.User
		pages int
		home  int
		entry bool
	}{
		{"the owner", f.owner, http.StatusOK, http.StatusOK, true},
		{"a project admin", admin, http.StatusOK, http.StatusOK, true},
		{"an instance admin", instanceAdmin, http.StatusOK, http.StatusOK, true},
		{"an editor", editor, http.StatusForbidden, http.StatusOK, false},
		{"someone outside the project", stranger, http.StatusForbidden, http.StatusForbidden, false},
		{"a role that only manages webhooks", integrator, http.StatusOK, http.StatusSeeOther, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := f.GetToken(tc.user)
			for _, path := range []string{"/webhooks", "/webhooks" + endpoint} {
				if res := workspaceSession(f.TestEnv, "/p/webhooks"+path, token); res.Code != tc.pages {
					t.Errorf("%s = %d, want %d", path, res.Code, tc.pages)
				}
			}
			home := workspaceSession(f.TestEnv, "/p/webhooks", token)
			if home.Code != tc.home || strings.Contains(home.Body.String(), `data-cy="btn-project-webhooks"`) != tc.entry {
				t.Errorf("the project page = %d, want %d with the webhooks entry: %t", home.Code, tc.home, tc.entry)
			}
			if home.Code == http.StatusSeeOther && home.Header().Get("Location") != "/p/webhooks/webhooks" {
				t.Errorf("the project page leads to %q", home.Header().Get("Location"))
			}
		})
	}

	other := f.CreateProject(f.owner, "Other", "other-webhook-pages")
	for _, path := range []string{"/p/" + other.Slug + "/webhooks" + endpoint, "/p/webhooks/webhooks/" + uuid.NewString(), "/p/webhooks/webhooks/none"} {
		if res := workspaceSession(f.TestEnv, path, f.token); res.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, res.Code)
		}
	}
}

func TestWebhookPageIsMissingWhereWebhooksAre(t *testing.T) {
	refused := func(t *testing.T, env *testutil.TestEnv, slug, token string) {
		t.Helper()
		if res := workspaceSession(env, "/p/"+slug+"/webhooks", token); res.Code != http.StatusForbidden {
			t.Errorf("the page = %d, want 403", res.Code)
		}
		home := workspaceSession(env, "/p/"+slug, token)
		if home.Code != http.StatusOK || strings.Contains(home.Body.String(), "btn-project-webhooks") {
			t.Errorf("the project page = %d, or it shows the webhooks entry", home.Code)
		}
	}
	t.Run("webhooks off", func(t *testing.T) {
		env := testutil.NewTestEnv(t, withWebhooks, func(cfg *config.Config) { cfg.Webhooks.Enabled = false })
		owner := env.CreateUser("off-owner@example.test", "Owner", false)
		env.CreateProject(owner, "Off", "off")
		refused(t, env, "off", env.GetToken(owner))
	})
	t.Run("personal workspace", func(t *testing.T) {
		env := testutil.NewTestEnv(t, withWebhooks)
		admin := env.CreateUser("page-workspace-admin@example.test", "Admin", true)
		saveWorkspaceSettings(t, env, env.GetToken(admin), map[string]any{"personal_workspaces_enabled": true})
		refused(t, env, openWorkspace(t, env, env.GetToken(admin)).Slug, env.GetToken(admin))
	})
}

func TestWebhookPageWithoutAnEncryptionKey(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.Webhooks.Enabled = true })
	owner := env.CreateUser("page-no-key@example.test", "Owner", false)
	env.CreateProject(owner, "No key", "no-key")
	res := workspaceSession(env, "/p/no-key/webhooks", env.GetToken(owner))
	env.AssertStatus(res, http.StatusOK)
	if body := res.Body.String(); !strings.Contains(body, "settings.encryption_key") || strings.Contains(body, `data-cy="btn-new-webhook"`) {
		t.Error("the page offers a form that fails, or does not name the missing setting")
	}
}

func TestWebhookPagesShowStateAndNoSecret(t *testing.T) {
	f := newWebhookFixture(t)
	endpoint := f.create(t, model.EventFileUploaded, model.EventFileVersionCreated)
	item := "/" + endpoint.ID.String()
	replaced := decodeData[createdWebhook](t, f.Request(http.MethodPost, f.path(item+"/secret"), nil, f.token), http.StatusOK)

	show := func(name, path string, want ...string) string {
		t.Helper()
		res := f.page(path)
		f.AssertStatus(res, http.StatusOK)
		body := res.Body.String()
		for _, text := range want {
			if !strings.Contains(body, text) {
				t.Errorf("%s does not show %q", name, text)
			}
		}
		for _, secret := range []string{endpoint.Secret, replaced.Secret, "whsec_"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s shows a signing secret", name)
			}
		}
		return body
	}

	show("a new webhook", "", ">On<", endpoint.URL, "Files: uploaded, given a new version", "(1 of 5)")
	show("a webhook without deliveries", item, "No deliveries")

	f.upload(t, "sent.txt")
	f.deliver(t)
	f.receiver.answer(http.StatusServiceUnavailable)
	f.upload(t, "refused.txt")
	f.deliver(t)
	if body := show("the deliveries", item, "File uploaded", "/sent.txt", ">Delivered<", "/refused.txt", ">Waiting<", "Receiver answered with an error (503)"); strings.Contains(body, "btn-retry-delivery") || strings.Contains(body, "receiver-answer-text") {
		t.Error("the page offers to retry a delivery that is not over, or shows the receiver's answer")
	}
	f.exec(t, `UPDATE webhook_deliveries SET status = 'failed', next_attempt_at = NULL WHERE status = 'waiting'`)
	f.exec(t, `INSERT INTO webhook_deliveries (id, endpoint_id, status, reason, skipped_count, skipped_on, first_due_at, created_at)
		VALUES (gen_random_uuid(), $1, 'not_sent', 'queue full', 12, CURRENT_DATE, now(), now())`, endpoint.ID)
	if body := show("a failed delivery", item, ">Failed<", "12 events not sent: queue full"); strings.Count(body, `data-cy="btn-retry-delivery"`) != 1 {
		t.Error("only the failed delivery should have a retry button")
	}

	f.exec(t, `UPDATE webhook_endpoints SET paused_at = now()`)
	show("a paused webhook", "", ">Paused<", "No delivery got through for 24 hours", `data-cy="btn-resume-webhook"`)
	if body := show("a paused webhook's deliveries", item, "Resume the webhook to retry a delivery."); strings.Contains(body, "btn-retry-delivery") {
		t.Error("the page offers a retry that the server refuses")
	}
	f.AssertStatus(f.Request(http.MethodPatch, f.path(item), map[string]any{"enabled": false, "event_types": model.FileEventTypes}, f.token), http.StatusOK)
	show("a webhook that is off", "", ">Off<", "All events", "Turn on")

	f.exec(t, `INSERT INTO webhook_deliveries (id, endpoint_id, status, reason, skipped_count, skipped_on, first_due_at, created_at)
		SELECT gen_random_uuid(), $1, 'not_sent', 'queue full', 1, CURRENT_DATE - n, now(), now() - n * interval '1 hour' FROM generate_series(1, 50) n`, endpoint.ID)
	show("the first page", item, "Page 1 of 2", "Older")
	show("the second page", item+"?page=2", "Page 2 of 2", "Newer")
}

func TestWebhookPageNamesEveryEventType(t *testing.T) {
	f := newWebhookFixture(t)
	f.create(t)
	body := f.page("").Body.String()
	for _, eventType := range model.FileEventTypes {
		_, rest, found := strings.Cut(body, `value="`+eventType+`"`)
		label, _, _ := strings.Cut(rest, "</label>")
		_, label, _ = strings.Cut(label, "/>")
		if !found || strings.TrimSpace(label) == "" {
			t.Errorf("%s has no labelled checkbox", eventType)
		}
	}
}
