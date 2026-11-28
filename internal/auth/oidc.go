package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/mr-karan/filemonk/internal/config"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// OIDCProvider represents an OIDC provider
type OIDCProvider struct {
	Name         string
	OAuth2Config *oauth2.Config
	Verifier     *oidc.IDTokenVerifier
	UserInfoURL  string
	IsOIDC       bool
}

const (
	OIDCLoginPath    = "/login"
	OIDCCallbackPath = "/callback"
)

// OIDCManager manages OIDC providers
type OIDCManager struct {
	providers map[string]*OIDCProvider
	authURL   string
}

// NewOIDCManager creates a new OIDCManager
func NewOIDCManager(ctx context.Context, providers map[string]config.OIDCProviderConfig, authURL string) (*OIDCManager, error) {
	m := &OIDCManager{
		providers: make(map[string]*OIDCProvider),
		authURL:   strings.TrimRight(authURL, "/"),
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

func (m *OIDCManager) LoginURL(name string) string {
	return m.authURL + OIDCLoginPath + "/" + name
}

// setupProvider sets up an OIDC provider
func (m *OIDCManager) setupProvider(ctx context.Context, name string, cfg config.OIDCProviderConfig) (*OIDCProvider, error) {
	redirectURL := m.authURL + OIDCCallbackPath + "/" + name

	switch name {
	case "google":
		return m.setupGoogleProvider(ctx, cfg, redirectURL)
	case "github":
		return m.setupGitHubProvider(cfg, redirectURL)
	default:
		return m.setupGenericOIDCProvider(ctx, name, cfg, redirectURL)
	}
}

// setupGoogleProvider sets up Google OIDC
func (m *OIDCManager) setupGoogleProvider(ctx context.Context, cfg config.OIDCProviderConfig, redirectURL string) (*OIDCProvider, error) {
	provider, err := oidc.NewProvider(ctx, "https://accounts.google.com")
	if err != nil {
		return nil, fmt.Errorf("failed to create Google OIDC provider: %w", err)
	}

	oauth2Config := &oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		RedirectURL:  redirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
	}

	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})

	return &OIDCProvider{
		Name:         "google",
		OAuth2Config: oauth2Config,
		Verifier:     verifier,
		IsOIDC:       true,
	}, nil
}

// setupGitHubProvider sets up GitHub OAuth (not OIDC)
func (m *OIDCManager) setupGitHubProvider(cfg config.OIDCProviderConfig, redirectURL string) (*OIDCProvider, error) {
	oauth2Config := &oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		RedirectURL:  redirectURL,
		Endpoint:     github.Endpoint,
		Scopes:       []string{"user:email", "read:user"},
	}

	return &OIDCProvider{
		Name:         "github",
		OAuth2Config: oauth2Config,
		UserInfoURL:  "https://api.github.com/user",
		IsOIDC:       false, // GitHub uses OAuth2, not OIDC
	}, nil
}

// setupGenericOIDCProvider sets up a generic OIDC provider
func (m *OIDCManager) setupGenericOIDCProvider(ctx context.Context, name string, cfg config.OIDCProviderConfig, redirectURL string) (*OIDCProvider, error) {
	if cfg.IssuerURL == "" {
		return nil, fmt.Errorf("issuer URL required for provider %s", name)
	}

	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create OIDC provider: %w", err)
	}

	oauth2Config := &oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		RedirectURL:  redirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
	}

	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})

	return &OIDCProvider{
		Name:         name,
		OAuth2Config: oauth2Config,
		Verifier:     verifier,
		IsOIDC:       true,
	}, nil
}

// GetProvider returns a provider by name
func (m *OIDCManager) GetProvider(name string) (*OIDCProvider, bool) {
	provider, ok := m.providers[name]
	return provider, ok
}

// ListProviders returns the list of available providers
func (m *OIDCManager) ListProviders() []string {
	var names []string
	for name := range m.providers {
		names = append(names, name)
	}
	return names
}

// UserInfo represents user info from an OIDC provider
type UserInfo struct {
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

// GetUserInfo retrieves user info from an OIDC provider
func (p *OIDCProvider) GetUserInfo(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
	if p.IsOIDC {
		return p.getOIDCUserInfo(ctx, token)
	}
	return p.getOAuth2UserInfo(ctx, token)
}

// getOIDCUserInfo retrieves user info from an OIDC provider
func (p *OIDCProvider) getOIDCUserInfo(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, fmt.Errorf("no id_token in token response")
	}

	idToken, err := p.Verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("failed to verify id_token: %w", err)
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

	return &UserInfo{
		Subject:       claims.Subject,
		Email:         claims.Email,
		EmailVerified: bool(claims.EmailVerified),
		Name:          claims.Name,
		AvatarURL:     claims.Picture,
	}, nil
}

// getOAuth2UserInfo retrieves user info from an OAuth2 provider (like GitHub)
func (p *OIDCProvider) getOAuth2UserInfo(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
	client := p.OAuth2Config.Client(ctx, token)
	resp, err := client.Get(p.UserInfoURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get user info: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if p.Name == "github" {
		return parseGitHubUserInfo(resp.Body)
	}

	return nil, fmt.Errorf("unknown OAuth2 provider: %s", p.Name)
}

// parseGitHubUserInfo parses GitHub user info response
func parseGitHubUserInfo(body io.ReadCloser) (*UserInfo, error) {
	var ghUser struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}

	if err := json.NewDecoder(body).Decode(&ghUser); err != nil {
		return nil, fmt.Errorf("failed to decode GitHub user: %w", err)
	}

	name := ghUser.Name
	if name == "" {
		name = ghUser.Login
	}

	return &UserInfo{
		Subject: fmt.Sprintf("%d", ghUser.ID),
		Email:   ghUser.Email,
		// GitHub only publishes an address on the profile once it has been
		// confirmed, so an address arriving here at all is a verified one.
		EmailVerified: ghUser.Email != "",
		Name:          name,
		AvatarURL:     ghUser.AvatarURL,
	}, nil
}
