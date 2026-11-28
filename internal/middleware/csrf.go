package middleware

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/mr-karan/filemonk/internal/httpx"
)

// CSRF rejects cookie-authenticated state-changing requests that did not
// originate from this site.
//
// SameSite=Lax on the session cookie is not sufficient on its own: SameSite
// is *site*-scoped, not origin-scoped. A hostile sibling such as
// evil.example.com is same-site with files.example.com, so its cross-origin
// form POST still carries the session cookie. Any endpoint that accepts a
// form-encoded body — or an empty one — is reachable that way.
//
// Requests carrying an Authorization header are exempt: a bearer token or PAT
// is not attached by the browser automatically, so there is nothing to forge.
func CSRF(baseURL string) func(http.Handler) http.Handler {
	expected := originOf(baseURL)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isSafeMethod(r.Method) || r.Header.Get("Authorization") != "" {
				next.ServeHTTP(w, r)
				return
			}

			// Origin is sent on every cross-origin request and on same-origin
			// unsafe methods; Referer is the fallback for the rare client
			// that omits it.
			source := r.Header.Get("Origin")
			if source == "" {
				source = originOf(r.Header.Get("Referer"))
			}

			// No origin information at all means a non-browser client, which
			// cannot be tricked into sending a cookie it does not hold.
			if source == "" {
				next.ServeHTTP(w, r)
				return
			}

			// An unusable expected origin means this middleware cannot do its
			// job. Refusing is the only safe answer: the previous behaviour
			// skipped the comparison entirely, so a deployment with no base URL
			// configured had no CSRF protection at all and no sign of it.
			// Config validation rejects that at startup; this is the backstop.
			if expected == "" {
				httpx.Error(w, http.StatusForbidden, "server origin is not configured")
				return
			}

			if source != expected {
				httpx.Error(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func isSafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// originOf reduces a URL to scheme://host, the form an Origin header takes.
func originOf(raw string) string {
	if raw == "" {
		return ""
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}

	return strings.ToLower(u.Scheme + "://" + u.Host)
}
