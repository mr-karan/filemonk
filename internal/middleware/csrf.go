package middleware

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/mr-karan/filemonk/internal/httpx"
)

const ShareUnlockCookie = "fm_share_unlock"

// CSRF rejects unsafe browser requests from other origins. Cookies require
// same-origin evidence even when both Origin and Referer are missing.
//
// A request is compared with the address it was sent to, not with every
// configured one: two addresses of the same instance are still separate
// origins, and neither may act on the other's session.
func CSRF(baseURLs httpx.BaseURLs) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isSafeMethod(r.Method) && !sameOriginOrCookieless(r, originOf(baseURLs.For(r))) {
				httpx.Error(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func sameOriginOrCookieless(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	site := r.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" {
		return false
	}
	if source := r.Header.Get("Origin"); source != "" {
		return source == expected
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		return originOf(ref) == expected
	}
	if site == "same-origin" {
		return true
	}

	for _, name := range [...]string{SessionCookie, RefreshCookie, ShareUnlockCookie} {
		if _, err := r.Cookie(name); !errors.Is(err, http.ErrNoCookie) {
			return false
		}
	}
	return r.URL.Path != "/login"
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
