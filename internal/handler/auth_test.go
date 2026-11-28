package handler_test

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/service"
)

func TestOAuthLoginRedirectUsesFreshURLSafeState(t *testing.T) {
	const baseURL = "https://files.example.com"
	providers, err := auth.NewOIDCManager(t.Context(), map[string]config.OIDCProviderConfig{
		"github": {ClientID: "test-client", ClientSecret: "test-secret"},
	}, baseURL+"/api/v1/auth")
	if err != nil {
		t.Fatal(err)
	}
	h := handler.NewAuthHandler(providers, false, nil, nil, nil, nil, baseURL,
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

		var cookie *http.Cookie
		for _, candidate := range res.Result().Cookies() {
			if candidate.Name == "oauth_state" {
				cookie = candidate
				break
			}
		}
		if cookie == nil || cookie.Value != state || !cookie.Secure || !cookie.HttpOnly {
			t.Fatal("login did not attach the current state in a secure HTTP-only cookie")
		}
	}
}
