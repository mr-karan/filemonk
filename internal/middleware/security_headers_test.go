package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecurityHeadersProtectDynamicResponses(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/projects", nil))

	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
		"Cache-Control":          "no-store",
	} {
		if got := rr.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestSecurityHeadersSetContentSecurityPolicy(t *testing.T) {
	res := httptest.NewRecorder()
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	policy := res.Header().Get("Content-Security-Policy")
	for _, directive := range []string{"object-src 'none'", "base-uri 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(policy, directive) {
			t.Errorf("Content-Security-Policy = %q, missing %q", policy, directive)
		}
	}
}

func TestSecurityHeadersAllowPerResponseFraming(t *testing.T) {
	res := httptest.NewRecorder()
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		SetFramePolicy(w, true, true)
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/preview", nil))
	policies := res.Header().Values("Content-Security-Policy")
	if len(policies) != 1 || !strings.Contains(policies[0], "frame-ancestors 'self'; sandbox") {
		t.Fatalf("preview CSP = %q, want one same-origin sandbox policy", policies)
	}
	if got := res.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("preview X-Frame-Options = %q, want SAMEORIGIN", got)
	}
}
