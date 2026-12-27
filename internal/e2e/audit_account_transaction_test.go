package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

const (
	auditedNewPassword   = "a-new-password-to-find"
	auditedRelayPassword = "a-relay-password-to-find"
)

func TestAccountChangesCommitTheirEvent(t *testing.T) {
	testChangesCommitTheirEvent(t, accountChanges)
}

func TestAccountChangesFailWithoutTheirEvent(t *testing.T) {
	testChangesFailWithoutTheirEvent(t, accountChanges)
}

func TestStorageLocationChangesCommitTheirEvent(t *testing.T) {
	testChangesCommitTheirEvent(t, storageLocationChanges)
}

func TestStorageLocationChangesFailWithoutTheirEvent(t *testing.T) {
	testChangesFailWithoutTheirEvent(t, storageLocationChanges)
}

// accountChanges are the ways to change users, passwords, tokens, service
// accounts and settings.
func accountChanges(t *testing.T, env *testutil.TestEnv) []auditedChange {
	t.Helper()
	admin := env.CreateUser("account-admin@test.com", "Admin", true)
	token := env.GetToken(admin)
	settings := env.Settings.Get()
	settings.PersonalWorkspacesEnabled = true
	if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
		t.Fatal(err)
	}

	names := 0
	name := func(prefix string) string {
		names++
		return fmt.Sprintf("%s-%d", prefix, names)
	}
	newUser := func(isAdmin bool) *model.User {
		return env.CreateUser(name("user")+"@test.com", "User", isAdmin)
	}
	userPath := func(user *model.User) string { return "/api/v1/users/" + user.ID.String() }
	newServiceAccount := func(t *testing.T) *model.User {
		t.Helper()
		account, err := env.UserRepo.CreateServiceAccount(t.Context(), name("bot"), name("bot")+"@"+repository.ServiceAccountDomain, nil)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	accountPath := func(account *model.User) string { return "/api/v1/service-accounts/" + account.ID.String() }
	newToken := func(t *testing.T, owner *model.User) string {
		t.Helper()
		pat, _, err := env.PATRepo.Create(t.Context(), owner.ID, name("token"), nil, model.PATScope{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pat.ID.String()
	}
	redeem := func(t *testing.T, user *model.User, purpose repository.TokenPurpose) *http.Request {
		t.Helper()
		_, raw, err := env.UserRepo.CreateInvite(t.Context(), user.ID, nil, time.Hour, purpose, nil)
		if err != nil {
			t.Fatal(err)
		}
		return auditedRequest(t, "", http.MethodPost, "/api/v1/auth/invite/redeem", map[string]any{"token": raw, "password": auditedNewPassword})
	}
	noRelay := func(t *testing.T) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(context.Background(), `DELETE FROM smtp_config`); err != nil {
			t.Error(err)
		}
	}
	api := func(t *testing.T, method, path string, body any) *http.Request {
		return auditedRequest(t, token, method, path, body)
	}

	return []auditedChange{
		{"create a user", []model.AuditAction{model.AuditUserCreate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPost, "/api/v1/users", map[string]any{"email": name("created") + "@test.com", "name": "Created"})
		}},
		{"invite a user again", []model.AuditAction{model.AuditUserInvite}, func(t *testing.T) *http.Request {
			user := &model.User{Email: name("invited") + "@test.com", Name: "Invited"}
			if _, _, err := env.UserRepo.CreateInvited(t.Context(), user, &admin.ID, time.Hour, nil); err != nil {
				t.Fatal(err)
			}
			return api(t, http.MethodPost, userPath(user)+"/invite", nil)
		}},
		{"accept an invitation", []model.AuditAction{model.AuditUserInviteRedeem}, func(t *testing.T) *http.Request {
			return redeem(t, newUser(false), repository.PurposeInvite)
		}},
		{"finish a password reset", []model.AuditAction{model.AuditUserPasswordResetCompleted}, func(t *testing.T) *http.Request {
			return redeem(t, newUser(false), repository.PurposePasswordReset)
		}},
		{"change a password", []model.AuditAction{model.AuditUserPasswordChange}, func(t *testing.T) *http.Request {
			user := newUser(false)
			if _, err := env.TokenRepo.Create(t.Context(), user.ID, name("session"), time.Now().Add(time.Hour), nil); err != nil {
				t.Fatal(err)
			}
			return auditedRequest(t, env.GetToken(user), http.MethodPut, "/api/v1/users/me/password",
				map[string]any{"current_password": "password123", "new_password": auditedNewPassword})
		}},
		{"change email notifications", []model.AuditAction{model.AuditUserEmailNotifications}, func(t *testing.T) *http.Request {
			return auditedRequest(t, env.GetToken(newUser(false)), http.MethodPut, "/api/v1/users/me/email-notifications", map[string]any{"enabled": false})
		}},
		{"unlink an identity", []model.AuditAction{model.AuditUserOIDCUnlink}, func(t *testing.T) *http.Request {
			user := newUser(false)
			if err := env.UserRepo.LinkOIDC(t.Context(), user.ID, "sso", "https://id.example.com", name("subject"), nil); err != nil {
				t.Fatal(err)
			}
			return api(t, http.MethodDelete, userPath(user)+"/identity", nil)
		}},
		{"give admin rights", []model.AuditAction{model.AuditUserAdminGrant}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newUser(false)), map[string]any{"is_admin": true})
		}},
		{"take away admin rights", []model.AuditAction{model.AuditUserAdminRevoke}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newUser(true)), map[string]any{"is_admin": false})
		}},
		{"rename a user", []model.AuditAction{model.AuditUserUpdate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newUser(false)), map[string]any{"name": name("renamed")})
		}},
		{"change the quota of a user", []model.AuditAction{model.AuditUserUpdate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newUser(false)), map[string]any{"storage_quota_bytes": 4096})
		}},
		{"change the workspace quota of a user", []model.AuditAction{model.AuditUserUpdate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newUser(false)), map[string]any{"personal_quota_bytes": 4096})
		}},
		{"change the quota of a service account", []model.AuditAction{model.AuditUserUpdate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newServiceAccount(t)), map[string]any{"storage_quota_bytes": 4096})
		}},
		{"delete a user", []model.AuditAction{model.AuditUserDelete}, func(t *testing.T) *http.Request {
			return api(t, http.MethodDelete, userPath(newUser(false)), nil)
		}},
		{"delete a user with a workspace", []model.AuditAction{model.AuditProjectDelete, model.AuditUserDelete}, func(t *testing.T) *http.Request {
			user := newUser(false)
			openWorkspace(t, env, env.GetToken(user))
			return api(t, http.MethodDelete, userPath(user), nil)
		}},
		{"create a service account", []model.AuditAction{model.AuditServiceAccountCreate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPost, "/api/v1/service-accounts", map[string]any{"name": name("created")})
		}},
		{"rename a service account", []model.AuditAction{model.AuditServiceAccountRename}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, accountPath(newServiceAccount(t)), map[string]any{"name": name("renamed")})
		}},
		{"rename a service account as a user", []model.AuditAction{model.AuditServiceAccountRename}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPatch, userPath(newServiceAccount(t)), map[string]any{"name": name("renamed")})
		}},
		{"delete a service account", []model.AuditAction{model.AuditServiceAccountDelete}, func(t *testing.T) *http.Request {
			return api(t, http.MethodDelete, accountPath(newServiceAccount(t)), nil)
		}},
		{"delete a service account as a user", []model.AuditAction{model.AuditServiceAccountDelete}, func(t *testing.T) *http.Request {
			return api(t, http.MethodDelete, userPath(newServiceAccount(t)), nil)
		}},
		{"issue a token", []model.AuditAction{model.AuditTokenIssue}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPost, "/api/v1/tokens", map[string]any{"name": name("issued")})
		}},
		{"revoke a token", []model.AuditAction{model.AuditTokenRevoke}, func(t *testing.T) *http.Request {
			return api(t, http.MethodDelete, "/api/v1/tokens/"+newToken(t, admin), nil)
		}},
		{"issue a token to a service account", []model.AuditAction{model.AuditTokenIssue}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPost, accountPath(newServiceAccount(t))+"/tokens", map[string]any{"name": name("issued")})
		}},
		{"revoke a token of a service account", []model.AuditAction{model.AuditTokenRevoke}, func(t *testing.T) *http.Request {
			account := newServiceAccount(t)
			return api(t, http.MethodDelete, accountPath(account)+"/tokens/"+newToken(t, account), nil)
		}},
		{"change settings", []model.AuditAction{model.AuditSettingsUpdate}, func(t *testing.T) *http.Request {
			return api(t, http.MethodPut, "/api/v1/admin/settings", map[string]any{"share_links_enabled": !env.Settings.Get().ShareLinksEnabled})
		}},
		{"save the mail relay", []model.AuditAction{model.AuditSettingsSMTPUpdate}, func(t *testing.T) *http.Request {
			t.Cleanup(func() { noRelay(t) })
			return api(t, http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
				"host": "127.0.0.1", "port": 1, "username": "relay", "password": auditedRelayPassword, "from_address": "files@test.com",
			})
		}},
		{"remove the mail relay", []model.AuditAction{model.AuditSettingsSMTPDelete}, func(t *testing.T) *http.Request {
			t.Cleanup(func() { noRelay(t) })
			if err := repository.NewSMTPRepository(env.DB).Save(t.Context(), &repository.SMTPConfig{
				Host: "127.0.0.1", Port: 1, FromAddress: "files@test.com", FromName: "FileMonk", TLSMode: repository.TLSNone,
			}, nil); err != nil {
				t.Fatal(err)
			}
			return api(t, http.MethodDelete, "/api/v1/admin/settings/smtp", nil)
		}},
	}
}

// storageLocationChanges sends its requests to the storage fixture, because the
// application cannot reach an S3 bucket in a test.
func storageLocationChanges(t *testing.T, env *testutil.TestEnv) []auditedChange {
	t.Helper()
	f := newStorageFixtureIn(t, env, &config.Config{})
	env.Router = f.router

	const path = "/api/v1/admin/settings/storage"
	location := func(mode string) map[string]any {
		body := map[string]any{
			"name": "Bucket", "type": "s3", "endpoint": "https://s3.example.com", "bucket": "bucket",
			"region": "us-east-1", "addressing": "path", "credential_mode": mode,
		}
		if mode == "stored" {
			body["access_key_id"], body["secret_access_key"] = probeAccessKey, probeSecretKey
		}
		return body
	}
	noLocation := func(t *testing.T) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(t.Context(), `DELETE FROM storage_locations WHERE type = 's3'`); err != nil {
			t.Fatal(err)
		}
	}
	return []auditedChange{
		{"add a location", []model.AuditAction{model.AuditStorageLocationCreate}, func(t *testing.T) *http.Request {
			noLocation(t)
			return auditedRequest(t, f.token, http.MethodPost, path, location("external"))
		}},
		{"add a location with credentials", []model.AuditAction{model.AuditStorageLocationCreate, model.AuditStorageCredentialCreate}, func(t *testing.T) *http.Request {
			noLocation(t)
			return auditedRequest(t, f.token, http.MethodPost, path, location("stored"))
		}},
		{"change a location", []model.AuditAction{model.AuditStorageLocationUpdate}, func(t *testing.T) *http.Request {
			noLocation(t)
			view := f.createS3Location(t, "Bucket", "bucket")
			body := location("stored")
			body["name"] = "Renamed"
			return auditedRequest(t, f.token, http.MethodPut, path+"/"+view.ID.String(), body)
		}},
	}
}

func TestAccountEventsHoldNoSecret(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.Settings.EncryptionKey = auditedEncryptionKey })
	changes := accountChanges(t, env)
	application := env.Router
	storageChanges := storageLocationChanges(t, env)
	storage := env.Router

	send := func(change auditedChange) {
		t.Helper()
		if res := sendAuditedChange(t, env, change.prepare(t)); res.Code >= 300 {
			t.Fatalf("%s: %d %s", change.name, res.Code, res.Body)
		}
	}
	secrets := []string{
		auditedNewPassword, auditedRelayPassword, "password123", probeAccessKey, probeSecretKey,
		repository.InvitePrefix, repository.ResetPrefix, repository.PersonalAccessTokenPrefix,
	}
	// Later changes delete some of the rows, so read them after every change.
	collect := func() {
		t.Helper()
		rows, err := env.DB.Pool.Query(t.Context(), `
			SELECT password_hash FROM users WHERE password_hash <> '' UNION SELECT token_hash FROM user_invites
			UNION SELECT token_hash FROM refresh_tokens UNION SELECT token_hash FROM personal_access_tokens
			UNION SELECT replace(encode(ciphertext, 'base64'), E'\n', '') FROM smtp_config WHERE ciphertext IS NOT NULL
			UNION SELECT replace(encode(ciphertext, 'base64'), E'\n', '') FROM storage_credentials`)
		if err != nil {
			t.Fatal(err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, found...)
	}
	env.Router = application
	for _, change := range changes {
		send(change)
		collect()
	}
	env.Router = storage
	for _, change := range storageChanges {
		send(change)
		collect()
	}
	env.AuditService.Stop()

	rows, err := env.DB.Pool.Query(t.Context(), `SELECT a::text FROM audit_logs a`)
	if err != nil {
		t.Fatal(err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < len(changes)+len(storageChanges) {
		t.Fatalf("%d events for %d changes", len(events), len(changes)+len(storageChanges))
	}
	for _, event := range events {
		for _, secret := range secrets {
			if strings.Contains(event, secret) {
				t.Errorf("an event holds the secret %q: %s", secret, event)
			}
		}
	}
}

// refuseEvents makes every write to the audit log fail until the returned
// function runs.
func refuseEvents(t *testing.T, env *testutil.TestEnv, trigger string) (allow func()) {
	t.Helper()
	if _, err := env.DB.Pool.Exec(t.Context(), `
		CREATE OR REPLACE FUNCTION test_refuse_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure';
		END;
		$$`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), trigger+` FOR EACH ROW EXECUTE FUNCTION test_refuse_event()`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := env.DB.Pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS test_refuse_event() CASCADE`); err != nil {
			t.Error(err)
		}
	}
}

const (
	refuseEventInsert = `CREATE TRIGGER test_refuse_event BEFORE INSERT ON audit_logs`
	refuseEventCommit = `CREATE CONSTRAINT TRIGGER test_refuse_event AFTER INSERT ON audit_logs DEFERRABLE INITIALLY DEFERRED`
)

func TestSSOAccountChangesNeedTheirEvent(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.Features.EnableRegistration = true
		cfg.Database.MaxConns = 1
	})
	defer env.Close()
	env.AuditService.Stop()
	setAllowedDomains(t, env, env.CreateUser("admin@example.com", "Admin", true), []string{"example.com"})

	for _, change := range []struct {
		name    string
		event   model.AuditAction
		prepare func(t *testing.T, user oidcfake.User)
	}{
		{"link an invited account", model.AuditUserOIDCLink, func(_ *testing.T, user oidcfake.User) {
			env.CreateUser(user.Email, user.Name, false)
		}},
		{"add the issuer to an old link", model.AuditUserOIDCLink, func(t *testing.T, user oidcfake.User) {
			account := env.CreateUser(user.Email, user.Name, false)
			if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE users SET oidc_provider = 'sso', oidc_subject = $1 WHERE id = $2`, user.Subject, account.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"sign up", model.AuditUserRegister, func(*testing.T, oidcfake.User) {}},
	} {
		for fault, trigger := range map[string]string{"insert": refuseEventInsert, "commit": refuseEventCommit} {
			t.Run(change.name+"/"+fault, func(t *testing.T) {
				subject := uuid.NewString()
				user := oidcfake.User{Subject: subject, Email: subject + "@example.com", Name: "Someone", EmailVerified: true}
				change.prepare(t, user)
				before, known := changeableRows(t, env), auditIDs(t, env)

				allow := refuseEvents(t, env, trigger)
				defer allow()
				assertSSOErrorRedirect(t, ssoSignIn(t, env, fake, user), "failed")
				if got := changeableRows(t, env); !slices.Equal(got, before) {
					t.Errorf("the failed sign-in left\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
				}
				if got := auditActionsSince(t, env, known); len(got) != 0 {
					t.Errorf("the failed sign-in left the events %v", got)
				}

				allow()
				if cookieValue(ssoSignIn(t, env, fake, user), middleware.SessionCookie) == "" {
					t.Fatal("no session after the audit log recovered")
				}
				if got := auditActionsSince(t, env, known); !slices.Equal(got, []model.AuditAction{change.event}) {
					t.Errorf("events = %v, want %s", got, change.event)
				}

				// Only the sign-in that changes the account needs its event.
				defer refuseEvents(t, env, trigger)()
				if cookieValue(ssoSignIn(t, env, fake, user), middleware.SessionCookie) == "" {
					t.Error("a later sign-in failed because of the audit log")
				}
			})
		}
	}
}

// signOuts are the two ways to sign out.
func signOuts(t *testing.T) map[string]func(raw string) *http.Request {
	return map[string]func(string) *http.Request{
		"API": func(raw string) *http.Request {
			return auditedRequest(t, "", http.MethodPost, "/api/v1/auth/logout", map[string]any{"refresh_token": raw})
		},
		"web": func(raw string) *http.Request {
			req := httptest.NewRequest(http.MethodPost, "http://localhost:8080/logout", nil)
			req.Header.Set("Origin", "http://localhost:8080")
			req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: raw})
			return req
		},
	}
}

func signOut(t *testing.T, env *testutil.TestEnv, user *model.User, request func(raw string) *http.Request) (repeat *http.Request) {
	t.Helper()
	raw, expiry, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, raw, expiry, nil); err != nil {
		t.Fatal(err)
	}
	if res := sendAuditedChange(t, env, request(raw)); res.Code >= 400 {
		t.Fatalf("sign out: %d %s", res.Code, res.Body)
	}
	stored, err := env.TokenRepo.GetByToken(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if stored.IsValid() {
		t.Error("the session still works after signing out")
	}
	return request(raw)
}

func TestSigningOutLeavesOneEvent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	users := map[uuid.UUID]*model.User{}
	for name, request := range signOuts(t) {
		user := env.CreateUser(strings.ToLower(name)+"-sign-out@test.com", "User", false)
		users[user.ID] = user
		// Neither the same token again nor an unknown one ends a session.
		for _, req := range []*http.Request{signOut(t, env, user, request), request("unknown")} {
			if res := sendAuditedChange(t, env, req); res.Code >= 400 {
				t.Errorf("%s: sign out without a session: %d %s", name, res.Code, res.Body)
			}
		}
	}

	entries := listAuditByAction(t, env, model.AuditUserLogout)
	if len(entries) != len(users) {
		t.Fatalf("%d events, want %d", len(entries), len(users))
	}
	for _, entry := range entries {
		if entry.UserID == nil || users[*entry.UserID] == nil {
			t.Errorf("event names the wrong account: %+v", entry)
			continue
		}
		user := users[*entry.UserID]
		if entry.ActorLabel != user.Email || entry.ResourceID == nil || *entry.ResourceID != user.ID {
			t.Errorf("event = %+v, want one about %s", entry, user.Email)
		}
		delete(users, user.ID)
	}
}

func TestSigningOutWorksWithoutTheAuditLog(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("sign-out@test.com", "User", false)
	defer refuseEvents(t, env, refuseEventInsert)()
	for _, request := range signOuts(t) {
		signOut(t, env, user, request)
	}
	if entries := listAuditByAction(t, env, model.AuditUserLogout); len(entries) != 0 {
		t.Errorf("events = %+v, want none", entries)
	}
}

// passwordSignIn signs in through the API or the page.
func passwordSignIn(env *testutil.TestEnv, page bool, email, password string) *httptest.ResponseRecorder {
	if !page {
		return env.Request(http.MethodPost, "/api/v1/auth/login", map[string]any{"email": email, "password": password}, "")
	}
	form := url.Values{"email": {email}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://localhost:8080")
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	return res
}

func TestPasswordSignInLeavesOneEvent(t *testing.T) {
	for _, page := range []bool{false, true} {
		t.Run(fmt.Sprintf("page=%t", page), func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			defer env.Close()
			user := env.CreateUser("password-sign-in@test.com", "User", false)
			signedIn := http.StatusOK
			if page {
				signedIn = http.StatusSeeOther
			}
			env.AssertStatus(passwordSignIn(env, page, user.Email, "a-wrong-password"), http.StatusUnauthorized)
			env.AssertStatus(passwordSignIn(env, page, "nobody@test.com", "password123"), http.StatusUnauthorized)
			env.AssertStatus(passwordSignIn(env, page, user.Email, "password123"), signedIn)

			entries := listAuditByAction(t, env, model.AuditUserPasswordLogin)
			if len(entries) != 1 {
				t.Fatalf("events = %+v, want one for the sign-in that worked", entries)
			}
			got := entries[0]
			if got.UserID == nil || *got.UserID != user.ID || got.ActorLabel != user.Email || got.ResourceType != "user" ||
				got.ResourceID == nil || *got.ResourceID != user.ID || got.IPAddress == "" {
				t.Errorf("event = %+v, want the account and its address", got)
			}
		})
	}
}

func TestPasswordSignInWorksWithoutTheAuditLog(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	user := env.CreateUser("unaudited-sign-in@test.com", "User", false)
	defer refuseEvents(t, env, refuseEventInsert)()
	env.AssertStatus(passwordSignIn(env, false, user.Email, "password123"), http.StatusOK)
	if entries := listAuditByAction(t, env, model.AuditUserPasswordLogin); len(entries) != 0 {
		t.Errorf("events = %+v, want none", entries)
	}
}

func TestUserUpdateEventNamesOldAndNewValues(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	token := env.GetToken(env.CreateUser("user-update-admin@test.com", "Admin", true))
	user := env.CreateUser("user-update@test.com", "Before", false)
	path := "/api/v1/users/" + user.ID.String()
	for _, body := range []map[string]any{
		{"name": "After", "storage_quota_bytes": 4096},
		{"name": "After", "storage_quota_bytes": 4096, "personal_quota_bytes": nil},
		{"is_admin": true},
	} {
		env.AssertStatus(env.Request(http.MethodPatch, path, body, token), http.StatusOK)
	}

	entries := listAuditByAction(t, env, model.AuditUserUpdate)
	if len(entries) != 1 {
		t.Fatalf("events = %+v, want one for the only change of a name or a quota", entries)
	}
	for key, want := range map[string]any{
		"name": "After", "email": user.Email, "old_name": "Before", "new_name": "After",
		"old_storage_quota_bytes": nil, "new_storage_quota_bytes": float64(4096),
		"old_personal_quota_bytes": nil, "new_personal_quota_bytes": nil,
	} {
		if got, ok := entries[0].Metadata[key]; !ok || got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
}

func TestFailedSettingsChangeIsNotUsed(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	token := env.GetToken(env.CreateUser("settings-failure@test.com", "Admin", true))
	before := env.Settings.Get()
	defer refuseEvents(t, env, refuseEventInsert)()
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{"share_require_password": !before.ShareRequirePassword}, token), http.StatusInternalServerError)
	if got := env.Settings.Get(); !reflect.DeepEqual(got, before) {
		t.Errorf("settings = %+v, want %+v", got, before)
	}
}

// Another process may have saved settings that this one has not loaded yet.
// The save does not change those.
func TestSettingsEventNamesWhatTheSaveReplaced(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	admin := env.CreateUser("settings-names@test.com", "Admin", true)
	settings := env.Settings.Get()
	if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE settings SET value = '5' WHERE key = 'trash_retention_days'`); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{"share_require_password": !settings.ShareRequirePassword}, env.GetToken(admin)), http.StatusOK)

	entries := listAuditByAction(t, env, model.AuditSettingsUpdate)
	want := model.JSONB{"name": "Instance settings", "changed_settings": []any{"share_require_password"}}
	if len(entries) != 1 || !reflect.DeepEqual(entries[0].Metadata["changed_settings"], want["changed_settings"]) || entries[0].Metadata["name"] != want["name"] {
		t.Errorf("events = %+v, want one with %v", entries, want)
	}
}

func TestMemberEventsNameTheReplacedRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("member-role-owner@test.com", "Owner", false)
	project := env.CreateProject(owner, "Member role", "member-role")
	token := env.GetToken(owner)
	for _, test := range []struct {
		method string
		body   any
		action model.AuditAction
	}{
		{http.MethodPatch, map[string]any{"role": "viewer"}, model.AuditMemberUpdate},
		{http.MethodDelete, nil, model.AuditMemberRemove},
	} {
		member := env.CreateUser(strings.ToLower(test.method)+"-member@test.com", "Member", false)
		env.AddMember(project.ID, member.ID, model.RoleViewer)
		res := requestDuringTransaction(t, env, func(tx pgx.Tx) {
			if _, err := tx.Exec(t.Context(), `
				UPDATE project_members SET role_id = (SELECT id FROM rbac_roles WHERE scope = 'project' AND slug = 'editor')
				WHERE project_id = $1 AND user_id = $2`, project.ID, member.ID); err != nil {
				t.Fatal(err)
			}
		}, func() *httptest.ResponseRecorder {
			return env.Request(test.method, "/api/v1/projects/"+project.Slug+"/members/"+member.ID.String(), test.body, token)
		}, func(pgx.Tx) {})
		if res.Code >= 300 {
			t.Fatalf("%s: %d %s", test.action, res.Code, res.Body)
		}
	}
	for _, action := range []model.AuditAction{model.AuditMemberUpdate, model.AuditMemberRemove} {
		entries := listAuditByAction(t, env, action)
		if len(entries) != 1 || entries[0].Metadata["old_role"] != "editor" || entries[0].Metadata["name"] != "Member" {
			t.Errorf("%s events = %+v, want one with the old role editor", action, entries)
		}
	}
}

func TestProjectUpdateEventNamesTheOwningTeam(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	env.AuditService.Stop()
	admin := env.CreateUser("owning-team@test.com", "Admin", true)
	project := env.CreateProject(admin, "Owned", "owning-team")
	first, second := env.CreateGroup(admin, "First"), env.CreateGroup(admin, "Second")
	path, token := "/api/v1/projects/"+project.Slug, env.GetToken(admin)

	for _, change := range []struct {
		body map[string]any
		want map[string]any
	}{
		{map[string]any{"owner_group_id": first.ID}, map[string]any{"old_team": nil, "old_team_id": nil, "new_team": "First", "new_team_id": first.ID.String()}},
		{map[string]any{"owner_group_id": second.ID}, map[string]any{"old_team": "First", "old_team_id": first.ID.String(), "new_team": "Second", "new_team_id": second.ID.String()}},
		{map[string]any{"description": "Same team"}, map[string]any{}},
		{map[string]any{"owner_group_id": uuid.Nil}, map[string]any{"old_team": "Second", "old_team_id": second.ID.String(), "new_team": nil, "new_team_id": nil}},
	} {
		known := auditIDs(t, env)
		env.AssertStatus(env.Request(http.MethodPatch, path, change.body, token), http.StatusOK)
		var raw []byte
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT metadata FROM audit_logs WHERE id <> ALL($1)`, known).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var metadata map[string]any
		if err := json.Unmarshal(raw, &metadata); err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for key, value := range metadata {
			if strings.HasPrefix(key, "old_team") || strings.HasPrefix(key, "new_team") {
				got[key] = value
			}
		}
		if !reflect.DeepEqual(got, change.want) {
			t.Errorf("after %v: event = %v, want %v", change.body, got, change.want)
		}
	}
}
