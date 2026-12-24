package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

const (
	OIDCLoginPath    = "/login"
	OIDCCallbackPath = "/callback"

	githubIssuer    = "https://github.com"
	oidcHTTPTimeout = 10 * time.Second
)

type OIDCProviderConfig struct {
	ClientID     string
	ClientSecret string
	IssuerURL    string
	DisplayName  string
	Scopes       []string
}

type ProviderInfo struct {
	Name        string
	DisplayName string
	// Issuer is what this provider stamps on an identity: the discovered
	// issuer for OIDC, and a fixed value for GitHub.
	Issuer string
}

// UsableIdentity reports whether a user linked under issuer can sign in
// through one of providers today. A link to a removed or renamed issuer
// cannot, so it must not count as a way back in.
func UsableIdentity(issuer *string, providers []ProviderInfo) bool {
	if issuer == nil || *issuer == "" {
		return false
	}
	for _, p := range providers {
		if p.Issuer == *issuer {
			return true
		}
	}
	return false
}

type OIDCProvider struct {
	name         string
	callbackPath string
	displayName  string
	issuer       string
	oauthConfig  *oauth2.Config
	httpClient   *http.Client
	oidcProvider *oidc.Provider
	verifier     *oidc.IDTokenVerifier
	isGitHub     bool
}

type OIDCManager struct {
	providers map[string]*OIDCProvider
	authPath  string
}

// NewOIDCManager serves sign-in under authPath. Methods that build a URL take
// the base URL the request arrived at, because the provider has to send the
// browser back to the address that holds its flow cookie.
func NewOIDCManager(ctx context.Context, providers map[string]OIDCProviderConfig, authPath string) (*OIDCManager, error) {
	m := &OIDCManager{
		providers: make(map[string]*OIDCProvider),
		authPath:  authPath,
	}

	for name, providerCfg := range providers {
		provider, err := m.setupProvider(ctx, name, providerCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to setup provider %s: %w", name, err)
		}
		m.providers[name] = provider
	}

	return m, nil
}

func (m *OIDCManager) LoginURL(baseURL, name string) string {
	return baseURL + m.authPath + OIDCLoginPath + "/" + name
}

func (m *OIDCManager) setupProvider(ctx context.Context, name string, cfg OIDCProviderConfig) (*OIDCProvider, error) {
	callbackPath := m.authPath + OIDCCallbackPath + "/" + name
	displayName := strings.TrimSpace(cfg.DisplayName)
	if displayName == "" {
		displayName = name
	}
	httpClient := &http.Client{Timeout: oidcHTTPTimeout}
	oauthConfig := &oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
	}
	if name == "github" {
		oauthConfig.Endpoint = github.Endpoint
		oauthConfig.Scopes = []string{"user:email", "read:user"}
		return &OIDCProvider{
			name:         name,
			callbackPath: callbackPath,
			displayName:  displayName,
			issuer:       githubIssuer,
			oauthConfig:  oauthConfig,
			httpClient:   httpClient,
			isGitHub:     true,
		}, nil
	}

	issuer := cfg.IssuerURL
	if name == "google" && issuer == "" {
		issuer = "https://accounts.google.com"
	}
	if issuer == "" {
		return nil, fmt.Errorf("issuer URL required for provider %s", name)
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, httpClient), issuer)
	if err != nil {
		return nil, fmt.Errorf("discover OIDC issuer: %w", err)
	}
	oauthConfig.Endpoint = provider.Endpoint()
	oauthConfig.Scopes = normalizeOIDCScopes(cfg.Scopes)
	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	// The discovery document's issuer is the value go-oidc checks every ID
	// token against, so it is the one a linked identity carries.
	var discovered struct {
		Issuer string `json:"issuer"`
	}
	if err := provider.Claims(&discovered); err != nil || discovered.Issuer == "" {
		return nil, fmt.Errorf("read issuer from discovery for provider %s: %w", name, err)
	}
	return &OIDCProvider{
		name:         name,
		callbackPath: callbackPath,
		displayName:  displayName,
		issuer:       discovered.Issuer,
		oauthConfig:  oauthConfig,
		httpClient:   httpClient,
		oidcProvider: provider,
		verifier:     verifier,
	}, nil
}

func normalizeOIDCScopes(configured []string) []string {
	if len(configured) == 0 {
		return []string{oidc.ScopeOpenID, "profile", "email"}
	}
	seen := make(map[string]bool, len(configured)+1)
	out := make([]string, 0, len(configured)+1)
	for _, raw := range configured {
		scope := strings.TrimSpace(raw)
		if scope == "" || seen[scope] {
			continue
		}
		seen[scope] = true
		out = append(out, scope)
	}
	if !seen[oidc.ScopeOpenID] {
		out = append([]string{oidc.ScopeOpenID}, out...)
	}
	return out
}

func (m *OIDCManager) GetProvider(name string) (*OIDCProvider, bool) {
	provider, ok := m.providers[name]
	return provider, ok
}

// Providers returns configured providers sorted by their configuration key.
func (m *OIDCManager) Providers() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(m.providers))
	for name, p := range m.providers {
		out = append(out, ProviderInfo{Name: name, DisplayName: p.displayName, Issuer: p.issuer})
	}
	slices.SortFunc(out, func(a, b ProviderInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Identity is the verified claim set produced by an OIDC or GitHub callback.
type Identity struct {
	Issuer  string
	Subject string
	Email   string
	// EmailVerified is whether the provider vouches for the address. Matching
	// an identity onto an account that already exists turns on it, so an
	// address the provider will not stand behind must not carry that weight.
	EmailVerified bool
	Name          string
	AvatarURL     string
}

// claimBool reads a claim that the specification says is a boolean but which
// providers also send as the strings "true" and "false". Decoding it strictly
// would fail the whole claim set — and with it the login — over a field only
// account matching reads.
type claimBool bool

func (b *claimBool) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true", `"true"`:
		*b = true
	default:
		*b = false
	}
	return nil
}

func (p *OIDCProvider) redirectURI(baseURL string) oauth2.AuthCodeOption {
	return oauth2.SetAuthURLParam("redirect_uri", baseURL+p.callbackPath)
}

// AuthCodeURL builds the authorization redirect URL with S256 PKCE and, for
// OIDC providers, a nonce.
func (p *OIDCProvider) AuthCodeURL(baseURL, state, nonce, verifier string) string {
	opts := []oauth2.AuthCodeOption{p.redirectURI(baseURL), oauth2.S256ChallengeOption(verifier)}
	if !p.isGitHub {
		opts = append(opts, oidc.Nonce(nonce))
	}
	return p.oauthConfig.AuthCodeURL(state, opts...)
}

// Exchange trades an authorization code and PKCE verifier for tokens using the
// provider's bounded HTTP client. baseURL must be the one AuthCodeURL was given.
func (p *OIDCProvider) Exchange(ctx context.Context, baseURL, code, verifier string) (*oauth2.Token, error) {
	ctx = oidc.ClientContext(ctx, p.httpClient)
	token, err := p.oauthConfig.Exchange(ctx, code, p.redirectURI(baseURL), oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("exchange authorization code: %w", err)
	}
	return token, nil
}

// Identity verifies the token response and extracts the user's identity.
func (p *OIDCProvider) Identity(ctx context.Context, token *oauth2.Token, nonce string) (*Identity, error) {
	ctx = oidc.ClientContext(ctx, p.httpClient)
	if p.isGitHub {
		return fetchGitHubIdentity(ctx, p.oauthConfig.Client(ctx, token))
	}
	return fetchOIDCIdentity(ctx, p.oidcProvider, p.verifier, token, nonce)
}

func fetchOIDCIdentity(
	ctx context.Context,
	provider *oidc.Provider,
	verifier *oidc.IDTokenVerifier,
	token *oauth2.Token,
	nonce string,
) (*Identity, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return nil, fmt.Errorf("no id_token in token response")
	}

	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("failed to verify id_token: %w", err)
	}
	if nonce == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 {
		return nil, fmt.Errorf("id_token nonce mismatch")
	}

	var claims struct {
		Subject       string    `json:"sub"`
		Email         string    `json:"email"`
		EmailVerified claimBool `json:"email_verified"`
		Name          string    `json:"name"`
		Picture       string    `json:"picture"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("failed to parse claims: %w", err)
	}

	subject := idToken.Subject
	if subject == "" {
		subject = claims.Subject
	}

	identity := &Identity{
		Issuer:        idToken.Issuer,
		Subject:       subject,
		Email:         claims.Email,
		EmailVerified: bool(claims.EmailVerified),
		Name:          claims.Name,
		AvatarURL:     claims.Picture,
	}

	if strings.TrimSpace(identity.Email) == "" {
		userInfo, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
		if err != nil {
			return nil, fmt.Errorf("failed to fetch userinfo: %w", err)
		}
		if userInfo.Subject == "" || userInfo.Subject != subject {
			return nil, fmt.Errorf("userinfo subject does not match id_token subject")
		}
		var uiClaims struct {
			Email         string    `json:"email"`
			EmailVerified claimBool `json:"email_verified"`
			Name          string    `json:"name"`
			Picture       string    `json:"picture"`
		}
		if err := userInfo.Claims(&uiClaims); err != nil {
			return nil, fmt.Errorf("failed to parse userinfo claims: %w", err)
		}
		identity.Email = uiClaims.Email
		identity.EmailVerified = bool(uiClaims.EmailVerified)
		if identity.Name == "" {
			identity.Name = uiClaims.Name
		}
		if identity.AvatarURL == "" {
			identity.AvatarURL = uiClaims.Picture
		}
	}

	return identity, nil
}

func fetchGitHubIdentity(ctx context.Context, client *http.Client) (*Identity, error) {
	var profile struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := readGitHubJSON(ctx, client, "/user", &profile); err != nil {
		return nil, fmt.Errorf("load GitHub profile: %w", err)
	}
	if profile.ID <= 0 {
		return nil, fmt.Errorf("GitHub profile is missing its account ID")
	}
	if profile.Email == "" {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		// A failed lookup leaves the email empty, and sign-in policy refuses
		// an identity with no verified email, linked or not.
		if err := readGitHubJSON(ctx, client, "/user/emails", &emails); err == nil {
			for _, address := range emails {
				if !address.Verified || address.Email == "" {
					continue
				}
				if profile.Email == "" || address.Primary {
					profile.Email = address.Email
				}
				if address.Primary {
					break
				}
			}
		}
	}
	if profile.Name == "" {
		profile.Name = profile.Login
	}
	return &Identity{
		Issuer:        githubIssuer,
		Subject:       fmt.Sprintf("%d", profile.ID),
		Email:         profile.Email,
		EmailVerified: profile.Email != "",
		Name:          profile.Name,
		AvatarURL:     profile.AvatarURL,
	}, nil
}

func readGitHubJSON(ctx context.Context, client *http.Client, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com"+path, nil)
	if err != nil {
		return fmt.Errorf("create GitHub request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("send GitHub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst); err != nil {
		return fmt.Errorf("decode GitHub response: %w", err)
	}
	return nil
}
