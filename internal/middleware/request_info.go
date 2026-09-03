package middleware

import (
	"context"
	"net"
	"net/http"
	"strings"
)

const (
	// clientIPKey and userAgentKey use the package's private contextKey type
	// (see context.go), so they cannot collide with another package's keys.
	clientIPKey  contextKey = "client_ip"
	userAgentKey contextKey = "user_agent"
)

// RequestInfo attaches the client IP and user agent to the request context so
// the audit log can record who acted and from where.
//
// Mount this after RealIP, which resolves forwarded headers into RemoteAddr.
//
// RealIP trusts X-Forwarded-For only from configured proxies. Read RemoteAddr
// here so this middleware uses the address RealIP approved.
func RequestInfo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), clientIPKey, clientIP(r))
		ctx = context.WithValue(ctx, userAgentKey, r.UserAgent())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ClientIPFromContext returns the recorded client IP, or "" if RequestInfo
// did not run. An empty value is deliberate: it stores as NULL rather than a
// plausible-looking placeholder that would hide a missing middleware.
func ClientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey).(string)
	return ip
}

// UserAgentFromContext returns the recorded user agent, or "".
func UserAgentFromContext(ctx context.Context) string {
	ua, _ := ctx.Value(userAgentKey).(string)
	return ua
}

// clientIP reports the peer address, which RealIP may already have
// rewritten from a forwarded header. Nothing is re-parsed here: one place
// decides what the client's address is.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// RequestBodyLimit applies the instance-wide body limit to ordinary requests.
//
// Upload handlers apply project and protocol limits. This middleware skips TUS,
// WebDAV, share drops, and shared-folder uploads because a lower global limit
// would break resumability or override the configured upload limit. It limits
// every other request, including JSON and form bodies.
func RequestBodyLimit(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if maxBytes > 0 && !uploadProtocolRequest(r) {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func uploadProtocolRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/dav/") {
		return true
	}
	for _, segment := range strings.Split(strings.Trim(r.URL.Path, "/"), "/") {
		if segment == "upload" {
			return true
		}
	}
	return false
}
