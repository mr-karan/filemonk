package handler_test

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/service"
)

func TestOAuthLoginRedirectUsesFreshURLSafeState(t *testing.T) {
	const baseURL = "https://files.example.com"
	providers, err := auth.NewOIDCManager(t.Context(), map[string]auth.OIDCProviderConfig{
		"github": {ClientID: "test-client", ClientSecret: "test-secret"},
	}, "/api/v1/auth")
	if err != nil {
		t.Fatal(err)
	}
	h := handler.NewAuthHandler(providers, service.OIDCLogin{}, nil, nil, nil, nil, httpx.NewBaseURLs(baseURL),
		service.PasswordLogin{}, nil, nil, nil, slog.New(slog.DiscardHandler))
	t.Cleanup(h.Close)
	router := chi.NewRouter()
	h.RegisterRoutes(router)

	states := make(map[string]bool)
	for range 8 {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/login/github", nil))
		if res.Code != http.StatusTemporaryRedirect {
			t.Fatalf("login returned %d: %s", res.Code, res.Body.String())
		}
		location, err := res.Result().Location()
		if err != nil {
			t.Fatal(err)
		}
		state := location.Query().Get("state")
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(state, "="))
		if err != nil || len(decoded) < 24 {
			t.Fatalf("redirect does not contain at least 24 URL-safe state bytes")
		}
		if states[state] {
			t.Fatal("login reused an OAuth state")
		}
		states[state] = true

		if location.Query().Get("code_challenge") == "" || location.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("login redirect does not carry an S256 PKCE code_challenge")
		}

		var cookie *http.Cookie
		for _, candidate := range res.Result().Cookies() {
			if candidate.Name == "__Host-fm_oidc" {
				cookie = candidate
				break
			}
		}
		if cookie == nil || !cookie.Secure || !cookie.HttpOnly || cookie.Path != "/" {
			t.Fatal("login did not attach a secure HTTP-only __Host-fm_oidc flow cookie")
		}

		raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
		if err != nil {
			t.Fatalf("flow cookie is not base64url: %v", err)
		}
		var flow struct {
			Provider string `json:"provider"`
			State    string `json:"state"`
			Nonce    string `json:"nonce"`
			Verifier string `json:"verifier"`
		}
		if err := json.Unmarshal(raw, &flow); err != nil {
			t.Fatalf("flow cookie JSON: %v", err)
		}
		if flow.Provider != "github" || flow.State != state || flow.Verifier == "" || flow.Nonce == "" {
			t.Fatalf("unexpected flow cookie payload: %+v", flow)
		}
	}
}
