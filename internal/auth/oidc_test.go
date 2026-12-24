package auth_test

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/testutil/oidcfake"
)

const testBaseURL = "https://files.example.com"

func newFakeProvider(t *testing.T, fake *oidcfake.Server, configure ...func(*auth.OIDCProviderConfig)) *auth.OIDCProvider {
	t.Helper()
	cfg := auth.OIDCProviderConfig{
		ClientID:     fake.ClientID,
		ClientSecret: fake.ClientSecret,
		IssuerURL:    fake.Issuer,
		DisplayName:  "Acme SSO",
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	mgr, err := auth.NewOIDCManager(t.Context(), map[string]auth.OIDCProviderConfig{
		"sso": cfg,
	}, "/api/v1/auth")
	if err != nil {
		t.Fatalf("NewOIDCManager: %v", err)
	}
	p, ok := mgr.GetProvider("sso")
	if !ok {
		t.Fatal("provider sso not registered")
	}
	return p
}

func exchangeFake(t *testing.T, p *auth.OIDCProvider, fake *oidcfake.Server, u oidcfake.User, opts ...oidcfake.Option) (*oauth2.Token, string) {
	t.Helper()
	verifier := oauth2.GenerateVerifier()
	nonce := "nonce-value-123456"
	authURL := p.AuthCodeURL(testBaseURL, "state-value-123456", nonce, verifier)
	code := fake.Code(authURL, u, opts...)
	token, err := p.Exchange(t.Context(), testBaseURL, code, verifier)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	return token, nonce
}

func TestIdentityAcceptsValidIDToken(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		Name:          "Sam Carter",
		EmailVerified: true,
	})

	id, err := p.Identity(t.Context(), token, nonce)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	if id.Issuer != fake.Issuer {
		t.Errorf("Issuer = %q, want %q", id.Issuer, fake.Issuer)
	}
	if id.Subject != "user-42" {
		t.Errorf("Subject = %q, want user-42", id.Subject)
	}
	if id.Email != "sam@example.com" {
		t.Errorf("Email = %q, want sam@example.com", id.Email)
	}
	if !id.EmailVerified {
		t.Error("EmailVerified = false, want true")
	}
	if id.Name != "Sam Carter" {
		t.Errorf("Name = %q, want Sam Carter", id.Name)
	}
}

func TestIdentityRejectsNonceMismatch(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, _ := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		EmailVerified: true,
	})

	if _, err := p.Identity(t.Context(), token, "different-nonce"); err == nil {
		t.Fatal("Identity accepted mismatched nonce")
	}
}

func TestIdentityRejectsWrongAudience(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		EmailVerified: true,
	}, oidcfake.WithIDTokenClaims(func(claims map[string]any) {
		claims["aud"] = "some-other-client"
	}))

	if _, err := p.Identity(t.Context(), token, nonce); err == nil {
		t.Fatal("Identity accepted token with wrong audience")
	}
}

func TestIdentityRejectsWrongIssuer(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		EmailVerified: true,
	}, oidcfake.WithIDTokenClaims(func(claims map[string]any) {
		claims["iss"] = "https://other.example.com"
	}))

	if _, err := p.Identity(t.Context(), token, nonce); err == nil {
		t.Fatal("Identity accepted token with wrong issuer")
	}
}

func TestIdentityRejectsExpiredToken(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		EmailVerified: true,
	}, oidcfake.WithIDTokenClaims(func(claims map[string]any) {
		claims["exp"] = time.Now().Add(-time.Hour).Unix()
	}))

	if _, err := p.Identity(t.Context(), token, nonce); err == nil {
		t.Fatal("Identity accepted expired token")
	}
}

func TestIdentityRejectsForeignSigningKey(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		EmailVerified: true,
	}, oidcfake.WithForeignKey())

	if _, err := p.Identity(t.Context(), token, nonce); err == nil {
		t.Fatal("Identity accepted token signed by a key absent from JWKS")
	}
}

func TestIdentityReadsEmailVerifiedAsBoolOrString(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	for _, tc := range []struct {
		name string
		raw  any
		want bool
	}{
		{"bool true", true, true},
		{"string true", "true", true},
		{"bool false", false, false},
		{"string false", "false", false},
		{"absent", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, nonce := exchangeFake(t, p, fake, oidcfake.User{
				Subject:       "user-42",
				Email:         "sam@example.com",
				EmailVerified: tc.raw,
			})
			id, err := p.Identity(t.Context(), token, nonce)
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}
			if id.EmailVerified != tc.want {
				t.Errorf("EmailVerified = %v, want %v", id.EmailVerified, tc.want)
			}
		})
	}
}

func TestIdentityFallsBackToUserInfoWhenIDTokenHasNoEmail(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject: "user-42",
	}, oidcfake.WithUserInfo(oidcfake.User{
		Subject:       "user-42",
		Email:         "sam@example.com",
		Name:          "Sam Carter",
		EmailVerified: "true",
	}))

	id, err := p.Identity(t.Context(), token, nonce)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	if id.Email != "sam@example.com" || !id.EmailVerified || id.Name != "Sam Carter" {
		t.Errorf("got identity %+v, want email/verified/name from UserInfo", id)
	}
}

func TestIdentityRejectsUserInfoSubjectMismatch(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	token, nonce := exchangeFake(t, p, fake, oidcfake.User{
		Subject: "user-42",
	}, oidcfake.WithUserInfo(oidcfake.User{
		Subject:       "different-subject",
		Email:         "sam@example.com",
		EmailVerified: true,
	}))

	if _, err := p.Identity(t.Context(), token, nonce); err == nil {
		t.Fatal("Identity accepted UserInfo response with mismatched subject")
	}
}

func TestAuthCodeURLCarriesPKCEAndNonce(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake)

	verifier := oauth2.GenerateVerifier()
	raw := p.AuthCodeURL(testBaseURL, "state-1", "nonce-1", verifier)
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse AuthCodeURL: %v", err)
	}
	q := parsed.Query()
	if q.Get("state") != "state-1" {
		t.Errorf("state = %q, want state-1", q.Get("state"))
	}
	if want := testBaseURL + "/api/v1/auth/callback/sso"; q.Get("redirect_uri") != want {
		t.Errorf("redirect_uri = %q, want %q", q.Get("redirect_uri"), want)
	}
	if q.Get("nonce") != "nonce-1" {
		t.Errorf("nonce = %q, want nonce-1", q.Get("nonce"))
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
	}
	if want := oauth2.S256ChallengeFromVerifier(verifier); q.Get("code_challenge") != want {
		t.Errorf("code_challenge = %q, want %q", q.Get("code_challenge"), want)
	}
}

func TestProviderHonoursConfiguredScopesAndAlwaysSendsOpenID(t *testing.T) {
	fake := oidcfake.New(t)
	p := newFakeProvider(t, fake, func(cfg *auth.OIDCProviderConfig) {
		cfg.Scopes = []string{"email", "urn:zitadel:iam:org:project:roles"}
	})

	raw := p.AuthCodeURL(testBaseURL, "state-1", "nonce-1", oauth2.GenerateVerifier())
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse AuthCodeURL: %v", err)
	}
	scopes := strings.Fields(parsed.Query().Get("scope"))
	for _, want := range []string{"openid", "email", "urn:zitadel:iam:org:project:roles"} {
		if !slices.Contains(scopes, want) {
			t.Errorf("scopes %v missing %q", scopes, want)
		}
	}
}
