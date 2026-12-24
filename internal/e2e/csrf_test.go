package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestCSRFRejectsForeignOrigins covers the gap SameSite cookies leave open.
//
// SameSite is site-scoped, not origin-scoped: a hostile sibling such as
// evil.example.com is same-site with files.example.com, so a form POST from it
// still carries the session cookie. Endpoints that accept a form-encoded body,
// an empty one, or JSON sent as text/plain are reachable that way.
func TestCSRFRejectsForeignOrigins(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("csrf@test.com", "Owner", true)
	token := env.GetToken(owner)

	// The attack rides the *cookie*, which the browser attaches on its own.
	// A bearer token is deliberately exempt from the origin check — nothing
	// attaches it automatically, so there is nothing to forge — which is why an
	// earlier version of this test, sending Authorization, could not detect a
	// missing check at all.
	post := func(origin, fetchSite, cookie string) int {
		body := strings.NewReader(`{"name":"CSRF","slug":"csrf-probe"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", body)
		// text/plain is a CORS-simple content type, so a browser sends it
		// cross-origin without a preflight. A JSON decoder does not care.
		req.Header.Set("Content-Type", "text/plain")
		req.AddCookie(&http.Cookie{Name: cookie, Value: token})
		if origin != "" {
			req.Header.Set("Origin", origin)
		}

		req.Header.Set("Sec-Fetch-Site", fetchSite)
		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)
		return w.Code
	}

	t.Run("a hostile sibling origin is refused", func(t *testing.T) {
		if got := post("http://evil.localhost", "", middleware.SessionCookie); got != http.StatusForbidden {
			t.Errorf("cross-origin POST returned %d, want 403 — SameSite alone does "+
				"not stop a sibling site", got)
		}
	})

	t.Run("the site's own origin is allowed", func(t *testing.T) {
		if got := post("http://localhost:8080", "", middleware.SessionCookie); got == http.StatusForbidden {
			t.Error("same-origin POST was refused")
		}
	})

	t.Run("a cookie requires origin evidence", func(t *testing.T) {
		for _, cookie := range []string{middleware.SessionCookie, middleware.RefreshCookie} {
			if got := post("", "", cookie); got != http.StatusForbidden {
				t.Errorf("POST with %s and no origin evidence = %d, want 403", cookie, got)
			}
		}
	})

	t.Run("fetch metadata can establish the origin", func(t *testing.T) {
		if got := post("", "same-origin", middleware.SessionCookie); got == http.StatusForbidden {
			t.Error("same-origin browser request was refused")
		}
		if got := post("", "same-site", middleware.SessionCookie); got != http.StatusForbidden {
			t.Errorf("same-site browser POST = %d, want 403", got)
		}
	})
}

// TestCSRFFailsClosedWithoutABaseURL covers what happens when the origin the
// middleware compares against is missing.
//
// The check used to be skipped entirely when the configured base URL was empty
// — so a deployment that had not set server.base_url had no CSRF protection at
// all, and nothing said so. Config validation now rejects that at startup, and
// the middleware refuses rather than waves traffic through if it ever sees it.
func TestCSRFFailsClosedWithoutABaseURL(t *testing.T) {
	handler := middleware.CSRF(httpx.BaseURLs{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://evil.example.com")

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403 — an unconfigured origin must fail closed, "+
			"not disable the check", w.Code)
	}

	// Safe methods stay unaffected: refusing GETs would take the site down
	// rather than protect it.
	safe := httptest.NewRequest(http.MethodGet, "/", nil)
	safe.Header.Set("Origin", "http://evil.example.com")

	sw := httptest.NewRecorder()
	handler.ServeHTTP(sw, safe)

	if sw.Code != http.StatusOK {
		t.Errorf("GET status = %d, want 200", sw.Code)
	}
}
