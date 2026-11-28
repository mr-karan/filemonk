package middleware

import "net/http"

const pageCSP = "object-src 'none'; base-uri 'self'; form-action 'self'"

// SetFramePolicy controls framing for this response. A same-origin PDF
// preview can opt in with sandbox enabled.
func SetFramePolicy(w http.ResponseWriter, sameOrigin, sandbox bool) {
	ancestors, frameOptions := "'none'", "DENY"
	if sameOrigin {
		ancestors, frameOptions = "'self'", "SAMEORIGIN"
	}
	policy := pageCSP + "; frame-ancestors " + ancestors
	if sandbox {
		policy += "; sandbox"
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("X-Frame-Options", frameOptions)
}

func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		SetFramePolicy(w, false, false)
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
		// Most routes contain authenticated or token-gated data. Static assets
		// explicitly replace this below with their versioned cache policy.
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
