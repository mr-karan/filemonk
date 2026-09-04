package middleware

import "net/http"

// SecurityHeaders sets browser protections that are safe for FileMonk's
// server-rendered pages and module-based Alpine bundle. A restrictive global
// CSP is intentionally not set here: the templates use inline Alpine
// expressions, so a nonce/hash migration must happen before enforcing one.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
		// Most routes contain authenticated or token-gated data. Static assets
		// explicitly replace this below with their versioned cache policy.
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
