package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

type OIDCProviderConfig struct {
	ClientID     string
	ClientSecret string
	IssuerURL    string
}

type OIDCProvider struct {
	OAuth2Config  *oauth2.Config
	fetchUserInfo func(context.Context, *oauth2.Token) (*UserInfo, error)
}

const (
	OIDCLoginPath    = "/login"
	OIDCCallbackPath = "/callback"
)

type OIDCManager struct {
	providers map[string]*OIDCProvider
	authURL   string
}

func NewOIDCManager(ctx context.Context, providers map[string]OIDCProviderConfig, authURL string) (*OIDCManager, error) {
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

func (m *OIDCManager) setupProvider(ctx context.Context, name string, cfg OIDCProviderConfig) (*OIDCProvider, error) {
	redirectURL := m.authURL + OIDCCallbackPath + "/" + name
	oauthConfig := &oauth2.Config{
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RedirectURL: redirectURL,
	}
	if name == "github" {
		oauthConfig.Endpoint = github.Endpoint
		oauthConfig.Scopes = []string{"user:email", "read:user"}
		return &OIDCProvider{
			OAuth2Config: oauthConfig,
			fetchUserInfo: func(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				return fetchGitHubUserInfo(ctx, oauthConfig.Client(ctx, token))
			},
		}, nil
	}

	issuer := cfg.IssuerURL
	if name == "google" {
		issuer = "https://accounts.google.com"
	}
	if issuer == "" {
		return nil, fmt.Errorf("issuer URL required for provider %s", name)
	}
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("discover OIDC issuer: %w", err)
	}
	oauthConfig.Endpoint = provider.Endpoint()
	oauthConfig.Scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	return &OIDCProvider{
		OAuth2Config: oauthConfig,
		fetchUserInfo: func(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
			return fetchOIDCUserInfo(ctx, verifier, token)
		},
	}, nil
}

func (m *OIDCManager) GetProvider(name string) (*OIDCProvider, bool) {
	provider, ok := m.providers[name]
	return provider, ok
}

func (m *OIDCManager) ListProviders() []string {
	var names []string
	for name := range m.providers {
		names = append(names, name)
	}
	return names
}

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

func (p *OIDCProvider) GetUserInfo(ctx context.Context, token *oauth2.Token) (*UserInfo, error) {
	return p.fetchUserInfo(ctx, token)
}

func fetchOIDCUserInfo(ctx context.Context, verifier *oidc.IDTokenVerifier, token *oauth2.Token) (*UserInfo, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, fmt.Errorf("no id_token in token response")
	}

	idToken, err := verifier.Verify(ctx, rawIDToken)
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

func fetchGitHubUserInfo(ctx context.Context, client *http.Client) (*UserInfo, error) {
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
		// An already linked account can still sign in by subject if its
		// private address is unavailable.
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
	return &UserInfo{
		Subject: fmt.Sprintf("%d", profile.ID), Email: profile.Email,
		EmailVerified: profile.Email != "", Name: profile.Name, AvatarURL: profile.AvatarURL,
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
