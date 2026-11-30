package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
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

func ssoSignIn(t *testing.T, env *testutil.TestEnv, fake *oidcfake.Server, user oidcfake.User, opts ...oidcfake.Option) *httptest.ResponseRecorder {
	t.Helper()
	return ssoSignInPath(t, env, fake, "/api/v1/auth/login/sso", user, opts...)
}

func ssoSignInPath(t *testing.T, env *testutil.TestEnv, fake *oidcfake.Server, loginPath string, user oidcfake.User, opts ...oidcfake.Option) *httptest.ResponseRecorder {
	t.Helper()
	loginReq := httptest.NewRequest(http.MethodGet, loginPath, nil)
	loginRec := httptest.NewRecorder()
	env.Router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("OIDC login returned %d: %s", loginRec.Code, loginRec.Body.String())
	}

	authURL := loginRec.Header().Get("Location")
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse login redirect %q: %v", authURL, err)
	}
	code := fake.Code(authURL, user, opts...)

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", parsed.Query().Get("state"))

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback/sso?"+q.Encode(), nil)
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

	sessionToken := cookieValue(cb, middleware.SessionCookie)
	if sessionToken == "" {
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

	redeemRR := env.Request(http.MethodPost, "/api/v1/auth/invite/redeem", map[string]string{
		"token":    inviteToken,
		"password": "new-secure-password-123",
	}, "")
	env.AssertStatus(redeemRR, http.StatusBadRequest)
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
}

func TestOIDCSignInBySubjectSurvivesEmailChange(t *testing.T) {
	fake := oidcfake.New(t)
	env := newOIDCEnv(t, fake)
	defer env.Close()

	user := env.CreateUser("original@example.com", "Sam Carter", false)
	if err := env.UserRepo.LinkOIDC(t.Context(), user.ID, "sso", fake.Issuer, "sub-sam"); err != nil {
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
}
