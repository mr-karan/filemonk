package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

func newOIDCEnv(t *testing.T, fake *oidcfake.Server, configure ...func(*config.Config)) *testutil.TestEnv {
	t.Helper()
	opts := append([]func(*config.Config){
		func(cfg *config.Config) {
			cfg.Features.EnableOIDC = true
			cfg.Auth.OIDC = map[string]config.OIDCProviderConfig{
				"sso": {
					ClientID:     fake.ClientID,
					ClientSecret: fake.ClientSecret,
					IssuerURL:    fake.Issuer,
					DisplayName:  "Acme SSO",
				},
			}
		},
	}, configure...)
	return testutil.NewTestEnv(t, opts...)
}

func startOIDCFlow(t *testing.T, env *testutil.TestEnv, loginPath string) (*httptest.ResponseRecorder, *url.URL) {
	t.Helper()
	loginReq := httptest.NewRequest(http.MethodGet, loginPath, nil)
	loginRec := httptest.NewRecorder()
	env.Router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("OIDC login returned %d: %s", loginRec.Code, loginRec.Body.String())
	}
	parsed, err := url.Parse(loginRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	return loginRec, parsed
}

func ssoSignIn(t *testing.T, env *testutil.TestEnv, fake *oidcfake.Server, user oidcfake.User, opts ...oidcfake.Option) *httptest.ResponseRecorder {
	t.Helper()
	return ssoSignInPath(t, env, fake, "/api/v1/auth/login/sso", user, opts...)
}

func ssoSignInPath(t *testing.T, env *testutil.TestEnv, fake *oidcfake.Server, loginPath string, user oidcfake.User, opts ...oidcfake.Option) *httptest.ResponseRecorder {
	t.Helper()
	loginRec, parsed := startOIDCFlow(t, env, loginPath)
	code := fake.Code(parsed.String(), user, opts...)

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", parsed.Query().Get("state"))

	login, err := url.Parse(loginPath)
	if err != nil {
		t.Fatalf("parse login path: %v", err)
	}
	provider := login.Path[strings.LastIndex(login.Path, "/")+1:]
	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/"+provider+"?"+q.Encode(), nil)
	for _, c := range loginRec.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	env.Router.ServeHTTP(cbRec, cbReq)
	return cbRec
}

func cookieValue(rr *httptest.ResponseRecorder, name string) string {
	for _, c := range rr.Result().Cookies() {
		if c.Name == name && c.Value != "" && c.MaxAge >= 0 {
			return c.Value
		}
	}
	return ""
}

func assertSSOErrorRedirect(t *testing.T, rr *httptest.ResponseRecorder, wantCode string) {
	t.Helper()
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body: %s", rr.Code, rr.Body.String())
	}
	loc, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location %q: %v", rr.Header().Get("Location"), err)
	}
	if loc.Path != "/login" || loc.Query().Get("sso_error") != wantCode {
		t.Fatalf("Location = %q, want /login?sso_error=%s", rr.Header().Get("Location"), wantCode)
	}
	if tok := cookieValue(rr, middleware.SessionCookie); tok != "" {
		t.Fatal("denied/failed callback must not issue a session cookie")
	}
}

func listAuditByAction(t *testing.T, env *testutil.TestEnv, action model.AuditAction) []*model.AuditLog {
	t.Helper()
	env.AuditService.Stop()
	entries, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(action), Limit: 50})
	if err != nil {
		t.Fatalf("list audit %s: %v", action, err)
	}
	return entries
}

func setAllowedDomains(t *testing.T, env *testutil.TestEnv, admin *model.User, domains []string) {
	t.Helper()
	s := env.Settings.Get()
	s.AllowedEmailDomains = domains
	if err := env.Settings.Save(t.Context(), s, admin.ID, nil); err != nil {
		t.Fatalf("save allowed domains: %v", err)
	}
}

func TestOIDCSignInLinksInvitedAccount(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	createRR := env.Request(http.MethodPost, "/api/v1/users", map[string]any{
		"email": "sam@example.com",
		"name":  "Sam Carter",
	}, env.GetToken(admin))
	env.AssertStatus(createRR, http.StatusCreated)
	inviteData := env.ParseResponse(createRR)["data"].(map[string]any)
	inviteToken := inviteData["invite_token"].(string)

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-sam",
		Email:         "sam@example.com",
		Name:          "Sam Carter",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)
	if loc := cb.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location = %q, want /", loc)
	}

	if cookieValue(cb, middleware.SessionCookie) == "" {
		t.Fatal("callback did not set session cookie")
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
	for _, c := range cb.Result().Cookies() {
		if c.MaxAge >= 0 {
			meReq.AddCookie(c)
		}
	}
	meRR := httptest.NewRecorder()
	env.Router.ServeHTTP(meRR, meReq)
	env.AssertStatus(meRR, http.StatusOK)
	if got := env.ParseResponse(meRR)["data"].(map[string]any)["email"]; got != "sam@example.com" {
		t.Errorf("users/me email = %v, want sam@example.com", got)
	}

	stored, err := env.UserRepo.GetByEmail(t.Context(), "sam@example.com")
	if err != nil || stored == nil {
		t.Fatalf("GetByEmail: %v", err)
	}
	if stored.OIDCIssuer == nil || *stored.OIDCIssuer != fake.Issuer {
		t.Errorf("OIDCIssuer = %v, want %q", stored.OIDCIssuer, fake.Issuer)
	}
	if stored.OIDCSubject == nil || *stored.OIDCSubject != "sub-sam" {
		t.Errorf("OIDCSubject = %v, want sub-sam", stored.OIDCSubject)
	}
	if stored.PasswordHash != "" {
		t.Fatal("expected an SSO-only account")
	}

	redeemRR := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem", map[string]string{
		"token":    inviteToken,
		"password": "new-secure-password-123",
	}, "")
	env.AssertStatus(redeemRR, http.StatusBadRequest)

	userPath := "/api/v1/users/" + stored.ID.String()
	adminToken := env.GetToken(admin)
	env.AssertStatus(env.Request(http.MethodPost, userPath+"/invite", nil, adminToken), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodDelete, userPath+"/identity", nil, adminToken), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodPost, userPath+"/invite", nil, adminToken), http.StatusConflict)

	env.AuditService.Stop()
	links, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditUserOIDCLink)})
	if err != nil || len(links) != 1 {
		t.Fatalf("user.oidc.link rows = %d (err=%v), want 1", len(links), err)
	}
	if links[0].Metadata["provider"] != "sso" || links[0].Metadata["issuer"] != fake.Issuer || links[0].Metadata["subject"] != "sub-sam" {
		t.Errorf("link metadata = %v", links[0].Metadata)
	}
	logins, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditUserOIDCLogin)})
	if err != nil || len(logins) != 1 {
		t.Fatalf("user.oidc.login rows = %d (err=%v), want 1", len(logins), err)
	}
	if logins[0].Metadata["provider"] != "sso" || logins[0].Metadata["issuer"] != fake.Issuer {
		t.Errorf("login metadata = %v", logins[0].Metadata)
	}
	if _, hasClaim := logins[0].Metadata["email_claim"]; hasClaim {
		t.Errorf("email_claim should be omitted when claim matches stored email: %v", logins[0].Metadata)
	}
}

func TestOIDCSignInBySubjectSurvivesEmailChange(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	user := env.CreateUser("original@example.com", "Sam Carter", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), user.ID, "sso", fake.Issuer, "sub-sam", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-sam",
		Email:         "renamed@example.com",
		Name:          "Sam Carter",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)

	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
	for _, c := range cb.Result().Cookies() {
		if c.MaxAge >= 0 {
			meReq.AddCookie(c)
		}
	}
	meRR := httptest.NewRecorder()
	env.Router.ServeHTTP(meRR, meReq)
	env.AssertStatus(meRR, http.StatusOK)
	data := env.ParseResponse(meRR)["data"].(map[string]any)
	if data["id"] != user.ID.String() {
		t.Errorf("signed in as %v, want %s", data["id"], user.ID)
	}
	if data["email"] != "original@example.com" {
		t.Errorf("email = %v, want original@example.com unchanged", data["email"])
	}

	logins := listAuditByAction(t, env, model.AuditUserOIDCLogin)
	if len(logins) != 1 {
		t.Fatalf("user.oidc.login rows = %d, want 1", len(logins))
	}
	if logins[0].Metadata["email_claim"] != "renamed@example.com" {
		t.Errorf("email_claim = %v, want renamed@example.com", logins[0].Metadata["email_claim"])
	}
}

func TestOIDCRegistrationCreatesAccountInAllowedDomain(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.Features.EnableRegistration = true
	})
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	setAllowedDomains(t, env, admin, []string{"example.com"})

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "new-sub",
		Email:         "newuser@example.com",
		Name:          "New User",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)
	if cookieValue(cb, middleware.SessionCookie) == "" {
		t.Fatal("expected session cookie for registered user")
	}

	stored, err := env.UserRepo.GetByEmail(t.Context(), "newuser@example.com")
	if err != nil || stored == nil {
		t.Fatalf("registered user not found: %v", err)
	}
	if stored.IsAdmin {
		t.Error("registered user must not be admin")
	}
	if stored.PasswordHash != "" {
		t.Error("registered SSO user must have no password hash")
	}
	if stored.OIDCIssuer == nil || *stored.OIDCIssuer != fake.Issuer {
		t.Errorf("OIDCIssuer = %v, want %q", stored.OIDCIssuer, fake.Issuer)
	}

	// Verify no project memberships.
	projectsRR := env.Request(http.MethodGet, "/api/v1/projects", nil, env.GetToken(stored))
	env.AssertStatus(projectsRR, http.StatusOK)
	page := env.ParseResponse(projectsRR)["data"].(map[string]any)
	if list := page["data"].([]any); len(list) != 0 {
		t.Errorf("new user has %d projects, want 0", len(list))
	}

	regs := listAuditByAction(t, env, model.AuditUserRegister)
	if len(regs) != 1 {
		t.Fatalf("user.register rows = %d, want 1", len(regs))
	}
	if regs[0].Metadata["provider"] != "sso" || regs[0].Metadata["issuer"] != fake.Issuer {
		t.Errorf("register metadata = %v", regs[0].Metadata)
	}
}

func TestOIDCLegacyProviderBindingIsUpgraded(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	user := env.CreateUser("legacy@example.com", "Legacy User", false)
	if _, err := env.DB.Pool.Exec(t.Context(),
		`UPDATE users SET oidc_provider = $1, oidc_subject = $2, oidc_issuer = NULL WHERE id = $3`,
		"sso", "legacy-sub", user.ID,
	); err != nil {
		t.Fatalf("seed legacy binding: %v", err)
	}

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "legacy-sub",
		Email:         "legacy@example.com",
		Name:          "Legacy User",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)

	stored, err := env.UserRepo.GetByID(t.Context(), user.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.OIDCIssuer == nil || *stored.OIDCIssuer != fake.Issuer {
		t.Errorf("OIDCIssuer = %v, want %q", stored.OIDCIssuer, fake.Issuer)
	}
	if stored.OIDCSubject == nil || *stored.OIDCSubject != "legacy-sub" {
		t.Errorf("OIDCSubject = %v, want legacy-sub", stored.OIDCSubject)
	}

	links := listAuditByAction(t, env, model.AuditUserOIDCLink)
	if len(links) != 1 {
		t.Fatalf("legacy upgrade user.oidc.link rows = %d, want 1", len(links))
	}
}

func TestOIDCUsesUserInfoWhenIDTokenHasNoEmail(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	env.CreateUser("userinfo@example.com", "Info User", false)

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject: "sub-userinfo",
	}, oidcfake.WithUserInfo(oidcfake.User{
		Subject:       "sub-userinfo",
		Email:         "userinfo@example.com",
		Name:          "Info User",
		EmailVerified: true,
	}))
	env.AssertStatus(cb, http.StatusSeeOther)
	if loc := cb.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location = %q, want /", loc)
	}
	if cookieValue(cb, middleware.SessionCookie) == "" {
		t.Fatal("expected session cookie after UserInfo fallback")
	}
}

func TestOIDCCallbackHonoursSafeNext(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	env.CreateUser("sam@example.com", "Sam Carter", false)

	cb := ssoSignInPath(t, env, fake, "/api/v1/auth/login/sso?next=/shared", oidcfake.User{
		Subject:       "sub-sam",
		Email:         "sam@example.com",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)
	if loc := cb.Header().Get("Location"); loc != "/shared" {
		t.Errorf("Location = %q, want /shared", loc)
	}

	cbEvil := ssoSignInPath(t, env, fake, "/api/v1/auth/login/sso?next=//evil.example", oidcfake.User{
		Subject:       "sub-sam",
		Email:         "sam@example.com",
		EmailVerified: true,
	})
	env.AssertStatus(cbEvil, http.StatusSeeOther)
	if loc := cbEvil.Header().Get("Location"); loc != "/" {
		t.Errorf("evil next Location = %q, want /", loc)
	}
}

func TestOIDCDeniesUnknownAccountWhenRegistrationOff(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "stranger-sub",
		Email:         "stranger@example.com",
		Name:          "Stranger",
		EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "no_account")

	if u, _ := env.UserRepo.GetByEmail(t.Context(), "stranger@example.com"); u != nil {
		t.Fatal("unknown user should not have been created")
	}
	denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
	if len(denied) != 1 || denied[0].Metadata["reason"] != "no_account" {
		t.Fatalf("denied audit = %+v", denied)
	}
}

func TestOIDCDeniesUnverifiedEmail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verified any
	}{
		{"bool false", false},
		{"claim absent", nil},
		{"string false", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := oidcfake.New(t)
			env := newOIDCEnv(t, fake, func(cfg *config.Config) {
				cfg.Features.EnableRegistration = true
			})
			defer env.Close()

			admin := env.CreateUser("admin@example.com", "Admin", true)
			setAllowedDomains(t, env, admin, []string{"example.com"})
			invited := env.CreateUser("sam@example.com", "Sam", false)

			cb := ssoSignIn(t, env, fake, oidcfake.User{
				Subject:       "sub-sam",
				Email:         "sam@example.com",
				EmailVerified: tc.verified,
			})
			assertSSOErrorRedirect(t, cb, "email_unverified")

			stored, _ := env.UserRepo.GetByID(t.Context(), invited.ID)
			if stored.OIDCSubject != nil {
				t.Fatal("invited account must remain unlinked when email is unverified")
			}

			denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
			if len(denied) != 1 || denied[0].Metadata["reason"] != "email_unverified" {
				t.Fatalf("denied audit = %+v", denied)
			}
		})
	}
}

func TestOIDCDeniesMissingEmail(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-no-email",
		EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "email_unverified")

	denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
	if len(denied) != 1 || denied[0].Metadata["reason"] != "email_missing" || denied[0].ActorLabel != "unknown" {
		t.Fatalf("denied audit = %+v", denied)
	}
}

func TestOIDCDeniesDomainOutsideAllowlist(t *testing.T) {
	t.Run("new identity with registration on", func(t *testing.T) {
		fake := oidcfake.New(t)
		env := newOIDCEnv(t, fake, func(cfg *config.Config) {
			cfg.Features.EnableRegistration = true
		})
		defer env.Close()

		admin := env.CreateUser("admin@example.com", "Admin", true)
		setAllowedDomains(t, env, admin, []string{"example.com"})

		cb := ssoSignIn(t, env, fake, oidcfake.User{
			Subject:       "sub-ext",
			Email:         "outsider@other.example",
			EmailVerified: true,
		})
		assertSSOErrorRedirect(t, cb, "domain_not_allowed")

		if u, _ := env.UserRepo.GetByEmail(t.Context(), "outsider@other.example"); u != nil {
			t.Fatal("outsider account should not be created")
		}
		denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
		if len(denied) != 1 || denied[0].Metadata["reason"] != "domain_not_allowed" {
			t.Fatalf("denied audit = %+v", denied)
		}
	})

	t.Run("invited account", func(t *testing.T) {
		fake := oidcfake.New(t)
		env := newOIDCEnv(t, fake)
		defer env.Close()

		admin := env.CreateUser("admin@example.com", "Admin", true)
		invited := env.CreateUser("contractor@other.example", "Contractor", false)
		setAllowedDomains(t, env, admin, []string{"example.com"})

		cb := ssoSignIn(t, env, fake, oidcfake.User{
			Subject:       "sub-contractor",
			Email:         "contractor@other.example",
			EmailVerified: true,
		})
		assertSSOErrorRedirect(t, cb, "domain_not_allowed")

		stored, _ := env.UserRepo.GetByID(t.Context(), invited.ID)
		if stored.OIDCSubject != nil {
			t.Fatal("invited account outside allowlist must remain unlinked")
		}
		denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
		if len(denied) != 1 || denied[0].Metadata["reason"] != "domain_not_allowed" {
			t.Fatalf("denied audit = %+v", denied)
		}
	})

	t.Run("returning linked user", func(t *testing.T) {
		fake := oidcfake.New(t)
		env := newOIDCEnv(t, fake)
		defer env.Close()

		admin := env.CreateUser("admin@example.com", "Admin", true)
		linked := env.CreateUser("contractor@other.example", "Contractor", false)
		if err := env.UserRepo.LinkOIDC(t.Context(), linked.ID, "sso", fake.Issuer, "sub-linked", nil); err != nil {
			t.Fatalf("LinkOIDC: %v", err)
		}
		setAllowedDomains(t, env, admin, []string{"example.com"})

		cb := ssoSignIn(t, env, fake, oidcfake.User{
			Subject:       "sub-linked",
			Email:         "contractor@other.example",
			EmailVerified: true,
		})
		assertSSOErrorRedirect(t, cb, "domain_not_allowed")

		denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
		if len(denied) != 1 || denied[0].Metadata["reason"] != "domain_not_allowed" {
			t.Fatalf("denied audit = %+v", denied)
		}
	})
}

func TestOIDCRegistrationRefusedWhileAllowlistEmpty(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.Features.EnableRegistration = true
	})
	defer env.Close()

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-new",
		Email:         "new@example.com",
		EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "no_account")

	if u, _ := env.UserRepo.GetByEmail(t.Context(), "new@example.com"); u != nil {
		t.Fatal("no account should be created while allowlist is empty")
	}
	denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
	if len(denied) != 1 || denied[0].Metadata["reason"] != "allowlist_required" {
		t.Fatalf("denied audit = %+v", denied)
	}
}

func TestOIDCDeniesEmailOwnedByAnotherIdentity(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	existing := env.CreateUser("sam@example.com", "Sam", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), existing.ID, "sso", fake.Issuer, "sub-original", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-reassigned",
		Email:         "sam@example.com",
		EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "identity_conflict")

	stored, _ := env.UserRepo.GetByID(t.Context(), existing.ID)
	if stored.OIDCSubject == nil || *stored.OIDCSubject != "sub-original" {
		t.Fatalf("existing binding changed to %v", stored.OIDCSubject)
	}
	denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
	if len(denied) != 1 || denied[0].Metadata["reason"] != "identity_conflict" {
		t.Fatalf("denied audit = %+v", denied)
	}
	if denied[0].ResourceID == nil || *denied[0].ResourceID != existing.ID {
		t.Errorf("conflict ResourceID = %v, want %s", denied[0].ResourceID, existing.ID)
	}
}

func TestOIDCDoesNotLinkServiceAccount(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	svc, err := env.UserRepo.CreateServiceAccount(t.Context(), "CI Bot", "bot@"+repository.ServiceAccountDomain, nil)
	if err != nil {
		t.Fatalf("CreateServiceAccount: %v", err)
	}

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-bot",
		Email:         svc.Email,
		EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "no_account")

	stored, _ := env.UserRepo.GetByID(t.Context(), svc.ID)
	if stored.OIDCSubject != nil {
		t.Fatal("service account must never be linked to an OIDC identity")
	}
	denied := listAuditByAction(t, env, model.AuditUserOIDCDenied)
	if len(denied) != 1 || denied[0].Metadata["reason"] != "no_account" {
		t.Fatalf("denied audit = %+v", denied)
	}
}

func TestOIDCCallbackRejectsStateMismatch(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	loginRec, parsed := startOIDCFlow(t, env, "/api/v1/auth/login/sso")
	code := fake.Code(parsed.String(), oidcfake.User{
		Subject: "sub-sam", Email: "sam@example.com", EmailVerified: true,
	})

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/sso?code="+url.QueryEscape(code)+"&state=wrong-state", nil)
	for _, c := range loginRec.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	env.Router.ServeHTTP(cbRec, cbReq)
	assertSSOErrorRedirect(t, cbRec, "failed")

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("protocol failure must not audit, got %d rows", len(denied))
	}
}

func TestOIDCCallbackRejectsMissingFlowCookie(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/sso?code=abc&state=xyz", nil)
	cbRec := httptest.NewRecorder()
	env.Router.ServeHTTP(cbRec, cbReq)
	assertSSOErrorRedirect(t, cbRec, "failed")

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("protocol failure must not audit, got %d rows", len(denied))
	}
}

func TestOIDCCallbackRejectsFlowCookieFromAnotherProvider(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.Auth.OIDC["github"] = config.OIDCProviderConfig{
			ClientID:     "gh-client",
			ClientSecret: "gh-secret",
		}
	})
	defer env.Close()

	loginRec, parsed := startOIDCFlow(t, env, "/api/v1/auth/login/github")
	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/sso?code=abc&state="+url.QueryEscape(parsed.Query().Get("state")), nil)
	for _, c := range loginRec.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	env.Router.ServeHTTP(cbRec, cbReq)
	assertSSOErrorRedirect(t, cbRec, "failed")

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("protocol failure must not audit, got %d rows", len(denied))
	}
}

func TestOIDCCallbackRejectsReplayedCode(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	env.CreateUser("sam@example.com", "Sam", false)

	loginRec, parsed := startOIDCFlow(t, env, "/api/v1/auth/login/sso")
	code := fake.Code(parsed.String(), oidcfake.User{
		Subject: "sub-sam", Email: "sam@example.com", EmailVerified: true,
	})
	cbURL := "/api/v1/auth/callback/sso?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(parsed.Query().Get("state"))

	firstReq := httptest.NewRequest(http.MethodGet, cbURL, nil)
	for _, c := range loginRec.Result().Cookies() {
		firstReq.AddCookie(c)
	}
	firstRec := httptest.NewRecorder()
	env.Router.ServeHTTP(firstRec, firstReq)
	env.AssertStatus(firstRec, http.StatusSeeOther)
	if firstRec.Header().Get("Location") != "/" {
		t.Fatalf("first callback Location = %q, want /", firstRec.Header().Get("Location"))
	}

	replayReq := httptest.NewRequest(http.MethodGet, cbURL, nil)
	for _, c := range loginRec.Result().Cookies() {
		replayReq.AddCookie(c)
	}
	replayRec := httptest.NewRecorder()
	env.Router.ServeHTTP(replayRec, replayReq)
	assertSSOErrorRedirect(t, replayRec, "failed")

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("replayed code must not write denied audit, got %d rows", len(denied))
	}
}

func TestOIDCCallbackRejectsInvalidIDToken(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	env.CreateUser("sam@example.com", "Sam", false)

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject: "sub-sam", Email: "sam@example.com", EmailVerified: true,
	}, oidcfake.WithForeignKey())
	assertSSOErrorRedirect(t, cb, "failed")

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("invalid ID token must not write denied audit, got %d rows", len(denied))
	}
}

func TestOIDCCallbackDoesNotEchoProviderError(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	loginRec, parsed := startOIDCFlow(t, env, "/api/v1/auth/login/sso")
	const payload = "<script>alert(1)</script>"
	q := url.Values{}
	q.Set("state", parsed.Query().Get("state"))
	q.Set("error", "access_denied")
	q.Set("error_description", payload)

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/sso?"+q.Encode(), nil)
	for _, c := range loginRec.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	env.Router.ServeHTTP(cbRec, cbReq)
	assertSSOErrorRedirect(t, cbRec, "cancelled")

	loginPage := env.Request(http.MethodGet, cbRec.Header().Get("Location"), nil, "")
	env.AssertStatus(loginPage, http.StatusOK)
	body := loginPage.Body.String()
	if strings.Contains(body, payload) {
		t.Fatal("login page echoed IdP error_description")
	}
	if !strings.Contains(body, "Sign-in was cancelled.") {
		t.Error("login page did not render the fixed cancellation message")
	}

	if denied := listAuditByAction(t, env, model.AuditUserOIDCDenied); len(denied) != 0 {
		t.Fatalf("provider error must not audit, got %d rows", len(denied))
	}
}

func TestOIDCFailuresAreRationed(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.RateLimit.LoginAttempts = 2
	})
	defer env.Close()

	for range 2 {
		cb := ssoSignIn(t, env, fake, oidcfake.User{
			Subject: "stranger", Email: "stranger@example.com", EmailVerified: true,
		})
		assertSSOErrorRedirect(t, cb, "no_account")
	}

	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject: "stranger", Email: "stranger@example.com", EmailVerified: true,
	})
	assertSSOErrorRedirect(t, cb, "rate_limited")
}

func TestLoginPageShowsSSOError(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	for _, tc := range []struct {
		code string
		want string
	}{
		{"domain_not_allowed", "Your email domain is not allowed on this instance."},
		{"email_unverified", "Your identity provider did not supply a verified email address. Verify it there and try again."},
		{"no_account", "There is no account for your address. Ask an administrator for an invitation."},
		{"identity_conflict", "This address already belongs to an account linked to a different identity. Ask an administrator."},
		{"cancelled", "Sign-in was cancelled."},
		{"rate_limited", "Too many attempts. Try again shortly."},
		{"failed", "Sign-in could not be completed. Try again."},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rr := env.Request(http.MethodGet, "/login?sso_error="+tc.code, nil, "")
			env.AssertStatus(rr, http.StatusOK)
			body := rr.Body.String()
			if !strings.Contains(body, `data-cy="sso-error"`) || !strings.Contains(body, tc.want) {
				t.Errorf("login page for %q missing expected alert text %q", tc.code, tc.want)
			}
		})
	}

	t.Run("unknown code renders no alert", func(t *testing.T) {
		rr := env.Request(http.MethodGet, "/login?sso_error=made_up_code", nil, "")
		env.AssertStatus(rr, http.StatusOK)
		body := rr.Body.String()
		if strings.Contains(body, `data-cy="sso-error"`) || strings.Contains(body, `role="alert"`) {
			t.Error("unknown sso_error code should render no alert")
		}
	})
}

func TestLoginPageOffersConfiguredProviders(t *testing.T) {
	t.Parallel()
	t.Run("configured provider renders button and display_name", func(t *testing.T) {
		fake := oidcfake.New(t)
		env := newOIDCEnv(t, fake)
		defer env.Close()

		rr := env.Request(http.MethodGet, "/login?next=/shared", nil, "")
		env.AssertStatus(rr, http.StatusOK)
		body := rr.Body.String()
		if !strings.Contains(body, `data-cy="btn-sso-sso"`) {
			t.Errorf("login page missing SSO button: %s", body)
		}
		if !strings.Contains(body, "Sign in with Acme SSO") {
			t.Error("login page missing provider display_name")
		}
		if !strings.Contains(body, `/api/v1/auth/login/sso?next=%2fshared`) && !strings.Contains(body, `/api/v1/auth/login/sso?next=%2Fshared`) {
			t.Errorf("login page SSO button did not preserve next parameter; body: %s", body)
		}

		provRR := env.Request(http.MethodGet, "/api/v1/auth/providers", nil, "")
		env.AssertStatus(provRR, http.StatusOK)
		list := env.ParseResponse(provRR)["data"].([]any)
		if len(list) != 1 {
			t.Fatalf("providers count = %d, want 1", len(list))
		}
		item := list[0].(map[string]any)
		if item["name"] != "sso" || item["display_name"] != "Acme SSO" {
			t.Errorf("providers item = %v", item)
		}
	})

	t.Run("no provider when OIDC is off", func(t *testing.T) {
		env := testutil.NewTestEnv(t)
		defer env.Close()

		rr := env.Request(http.MethodGet, "/login", nil, "")
		env.AssertStatus(rr, http.StatusOK)
		body := rr.Body.String()
		if strings.Contains(body, `data-cy="btn-sso-`) {
			t.Error("login page should render no SSO buttons when OIDC is disabled")
		}
		if !strings.Contains(body, `data-cy="login-form"`) {
			t.Error("login page missing password form when OIDC is disabled")
		}
	})
}

func TestAdminUnlinksIdentity(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	user := env.CreateUser("sam@example.com", "Sam Carter", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), user.ID, "sso", fake.Issuer, "sub-old", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	adminToken := env.GetToken(admin)
	unlinkRR := env.Request(http.MethodDelete, "/api/v1/users/"+user.ID.String()+"/identity", nil, adminToken)
	env.AssertStatus(unlinkRR, http.StatusNoContent)

	stored, err := env.UserRepo.GetByID(t.Context(), user.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.OIDCProvider != nil || stored.OIDCIssuer != nil || stored.OIDCSubject != nil {
		t.Errorf("identity fields not cleared: provider=%v issuer=%v subject=%v",
			stored.OIDCProvider, stored.OIDCIssuer, stored.OIDCSubject)
	}

	// Unlinking an already unlinked account returns 404.
	againRR := env.Request(http.MethodDelete, "/api/v1/users/"+user.ID.String()+"/identity", nil, adminToken)
	env.AssertStatus(againRR, http.StatusNotFound)

	// A later SSO sign-in with a new subject relinks by email.
	cb := ssoSignIn(t, env, fake, oidcfake.User{
		Subject:       "sub-new",
		Email:         "sam@example.com",
		Name:          "Sam Carter",
		EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)
	if loc := cb.Header().Get("Location"); loc != "/" {
		t.Fatalf("relink Location = %q, want /", loc)
	}

	relinked, err := env.UserRepo.GetByID(t.Context(), user.ID)
	if err != nil || relinked == nil {
		t.Fatalf("GetByID after relink: %v", err)
	}
	if relinked.OIDCSubject == nil || *relinked.OIDCSubject != "sub-new" {
		t.Errorf("OIDCSubject after relink = %v, want sub-new", relinked.OIDCSubject)
	}

	unlinks := listAuditByAction(t, env, model.AuditUserOIDCUnlink)
	if len(unlinks) != 1 {
		t.Fatalf("user.oidc.unlink rows = %d, want 1", len(unlinks))
	}
	if unlinks[0].Metadata["email"] != "sam@example.com" ||
		unlinks[0].Metadata["provider"] != "sso" ||
		unlinks[0].Metadata["issuer"] != fake.Issuer {
		t.Errorf("unlink audit metadata = %v", unlinks[0].Metadata)
	}
}

func TestUnlinkRequiresAdministrator(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	member := env.CreateUser("member@example.com", "Member", false)
	target := env.CreateUser("target@example.com", "Target", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), target.ID, "sso", fake.Issuer, "sub-target", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	rr := env.Request(http.MethodDelete, "/api/v1/users/"+target.ID.String()+"/identity", nil, env.GetToken(member))
	env.AssertStatus(rr, http.StatusForbidden)

	stored, _ := env.UserRepo.GetByID(t.Context(), target.ID)
	if stored.OIDCSubject == nil || *stored.OIDCSubject != "sub-target" {
		t.Fatal("non-admin request must not alter linked identity")
	}
}

func TestPasswordLoginCannotBeDisabledWithoutOIDC(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	rr := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusBadRequest)

	if !env.Settings.Get().PasswordLoginEnabled {
		t.Fatal("password_login_enabled should remain true")
	}
}

func TestPasswordLoginCannotBeDisabledByAdminWithoutLinkedIdentity(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	rr := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusBadRequest)

	if !env.Settings.Get().PasswordLoginEnabled {
		t.Fatal("password_login_enabled should remain true")
	}
}

func TestDisabledPasswordLoginRefusesPasswordPaths(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	if err := env.UserRepo.LinkOIDC(t.Context(), admin.ID, "sso", fake.Issuer, "sub-admin", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	invited := env.CreateUser("sam@example.com", "Sam", false)
	_, inviteToken, err := env.UserRepo.CreateInvite(t.Context(), invited.ID, &admin.ID, 24*60*60*1e9, repository.PurposeInvite, nil)
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}

	// Configure an SMTP relay so password_reset would otherwise be active.
	smtpRR := env.Request(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host":         "relay.example.test",
		"port":         25,
		"from_address": "filemonk@example.test",
		"tls_mode":     "none",
	}, env.GetToken(admin))
	env.AssertStatus(smtpRR, http.StatusOK)

	// Linked admin can disable password login.
	putRR := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, env.GetToken(admin))
	env.AssertStatus(putRR, http.StatusOK)

	// API password login -> 403.
	apiLogin := env.Request(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email":    admin.Email,
		"password": "password123",
	}, "")
	env.AssertStatus(apiLogin, http.StatusForbidden)

	// HTML form POST -> re-renders with the message and no session cookie.
	form := url.Values{"email": {admin.Email}, "password": {"password123"}}
	formReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formReq.Header.Set("Origin", "http://localhost:8080")
	formRR := httptest.NewRecorder()
	env.Router.ServeHTTP(formRR, formReq)
	env.AssertStatus(formRR, http.StatusForbidden)
	if !strings.Contains(formRR.Body.String(), "password sign-in is disabled on this instance") {
		t.Errorf("form submit body missing disabled message: %s", formRR.Body.String())
	}
	if cookieValue(formRR, middleware.SessionCookie) != "" {
		t.Fatal("disabled form login must not set session cookie")
	}

	// Invite redemption -> 403.
	redeemRR := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem", map[string]string{
		"token":    inviteToken,
		"password": "new-secure-password-123",
	}, "")
	env.AssertStatus(redeemRR, http.StatusForbidden)

	// Password reset request creates no reset token row.
	resetRR := env.Request(http.MethodPost, "/api/v1/auth/password-reset/request", map[string]string{
		"email": admin.Email,
	}, "")
	env.AssertStatus(resetRR, http.StatusAccepted)

	// /login hides the password form and still shows the SSO button.
	loginPage := env.Request(http.MethodGet, "/login", nil, "")
	env.AssertStatus(loginPage, http.StatusOK)
	if strings.Contains(loginPage.Body.String(), `data-cy="login-form"`) {
		t.Error("/login should not render login-form when password login is disabled")
	}
	if !strings.Contains(loginPage.Body.String(), `data-cy="btn-sso-sso"`) {
		t.Error("/login should still render SSO button when password login is disabled")
	}

	// /invite and /reset redirect to /login.
	for _, path := range []string{"/invite", "/reset"} {
		rr := env.Request(http.MethodGet, path, nil, "")
		env.AssertStatus(rr, http.StatusSeeOther)
		if loc := rr.Header().Get("Location"); loc != "/login" {
			t.Errorf("GET %s Location = %q, want /login", path, loc)
		}
	}

	// Capabilities reports both false.
	capsRR := env.Request(http.MethodGet, "/api/v1/auth/capabilities", nil, "")
	env.AssertStatus(capsRR, http.StatusOK)
	caps := env.ParseResponse(capsRR)["data"].(map[string]any)
	if caps["password_login"] != false || caps["password_reset"] != false {
		t.Errorf("capabilities = %v, want password_login=false password_reset=false", caps)
	}

	// Reset work runs in a single background worker, in order. Re-enable
	// passwords and request a reset for another account: once that token
	// exists, the worker has handled the earlier request for the admin.
	enableRR := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": true,
	}, env.GetToken(admin))
	env.AssertStatus(enableRR, http.StatusOK)
	control := env.CreateUser("control@example.com", "Control", false)
	controlRR := env.Request(http.MethodPost, "/api/v1/auth/password-reset/request", map[string]string{
		"email": control.Email,
	}, "")
	env.AssertStatus(controlRR, http.StatusAccepted)

	countResets := func(userID uuid.UUID) int {
		t.Helper()
		var n int
		if err := env.DB.Pool.QueryRow(t.Context(),
			`SELECT COUNT(*) FROM user_invites WHERE user_id = $1 AND purpose = 'password_reset'`,
			userID,
		).Scan(&n); err != nil {
			t.Fatalf("count reset tokens: %v", err)
		}
		return n
	}
	deadline := time.Now().Add(10 * time.Second)
	for countResets(control.ID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the control reset was never issued, so the worker never drained")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := countResets(admin.ID); n != 0 {
		t.Errorf("password reset tokens created while disabled = %d, want 0", n)
	}
}

// Turning passwords back on restores a fallback, so it cannot lock anyone out.
// An administrator with no linked identity may do it; it is the way back for
// one who still has a session after the linked administrator is removed.
func TestUnlinkedAdminCanReenablePasswordLogin(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	linked := env.CreateUser("linked@example.com", "Linked", true)
	if err := env.UserRepo.LinkOIDC(t.Context(), linked.ID, "sso", fake.Issuer, "sub-linked", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, env.GetToken(linked)), http.StatusOK)

	unlinked := env.CreateUser("unlinked@example.com", "Unlinked", true)
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": true,
	}, env.GetToken(unlinked)), http.StatusOK)
	if !env.Settings.Get().PasswordLoginEnabled {
		t.Fatal("an unlinked administrator could not turn password sign-in back on")
	}
}

// A link only counts if it can be used today. One made under an issuer that
// is no longer configured cannot sign anybody in.
func TestPasswordLoginGuardIgnoresLinksToUnconfiguredIssuers(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	if err := env.UserRepo.LinkOIDC(t.Context(), admin.ID, "github", "https://github.com", "4242", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, env.GetToken(admin)), http.StatusBadRequest)
	if !env.Settings.Get().PasswordLoginEnabled {
		t.Fatal("passwords were turned off by an admin whose only link is to an unconfigured issuer")
	}
}

// With passwords off, saving an allowlist that excludes your own domain would
// deny your next SSO sign-in, and there would be no other way in.
func TestAllowlistCannotExcludeAdminWhilePasswordsOff(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	if err := env.UserRepo.LinkOIDC(t.Context(), admin.ID, "sso", fake.Issuer, "sub-admin", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	token := env.GetToken(admin)
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": false,
	}, token), http.StatusOK)

	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"allowed_email_domains": []string{"other.example"},
	}, token), http.StatusBadRequest)
	if got := env.Settings.Get().AllowedEmailDomains; len(got) != 0 {
		t.Fatalf("allowlist saved as %v, want it unchanged", got)
	}

	// Including the admin's own domain is fine.
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"allowed_email_domains": []string{"other.example", "example.com"},
	}, token), http.StatusOK)

	// So is turning passwords back on and the allowlist off in one save.
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"password_login_enabled": true,
		"allowed_email_domains":  []string{"other.example"},
	}, token), http.StatusOK)
}

func TestPasswordLoginSettingIgnoredWhenOIDCOff(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	settings := env.Settings.Get()
	settings.PasswordLoginEnabled = false
	if err := env.Settings.Save(t.Context(), settings, admin.ID, nil); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	loginRR := env.Request(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email":    admin.Email,
		"password": "password123",
	}, "")
	env.AssertStatus(loginRR, http.StatusOK)

	loginPage := env.Request(http.MethodGet, "/login", nil, "")
	env.AssertStatus(loginPage, http.StatusOK)
	if !strings.Contains(loginPage.Body.String(), `data-cy="login-form"`) {
		t.Error("/login must show login-form when OIDC is off even if password_login_enabled is stored false")
	}
}

// Accounts are bound to (issuer, subject), not to the provider's key in the
// config, so renaming the key keeps every link.
func TestOIDCRenamingProviderKeyKeepsLinks(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake, func(cfg *config.Config) {
		cfg.Auth.OIDC = map[string]config.OIDCProviderConfig{
			"corp": {
				ClientID:     fake.ClientID,
				ClientSecret: fake.ClientSecret,
				IssuerURL:    fake.Issuer,
				DisplayName:  "Acme SSO",
			},
		}
	})
	defer env.Close()

	user := env.CreateUser("sam@example.com", "Sam Carter", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), user.ID, "sso", fake.Issuer, "sub-sam", nil); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	cb := ssoSignInPath(t, env, fake, "/api/v1/auth/login/corp", oidcfake.User{
		Subject: "sub-sam", Email: "sam@example.com", Name: "Sam Carter", EmailVerified: true,
	})
	env.AssertStatus(cb, http.StatusSeeOther)
	if loc := cb.Header().Get("Location"); loc != "/" {
		t.Fatalf("sign-in after renaming the provider key went to %q, want /", loc)
	}
	stored, err := env.UserRepo.GetByID(t.Context(), user.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.OIDCSubject == nil || *stored.OIDCSubject != "sub-sam" {
		t.Fatalf("link lost after renaming the provider key: subject %v", stored.OIDCSubject)
	}
}
