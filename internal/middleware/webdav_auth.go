package middleware

import (
	"errors"
	"net/http"

	"github.com/mr-karan/filemonk/internal/auth"
)

const webDAVRealm = `Basic realm="FileMonk WebDAV", charset="UTF-8"`

// WebDAVAuth accepts Basic credentials with an email and its owner's PAT.
func (a *Authenticator) WebDAVAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		email, token, ok := r.BasicAuth()
		if !ok || email == "" || token == "" {
			webDAVChallenge(w, "authentication required")
			return
		}

		user, err := a.patUser(r.Context(), token, email)
		switch {
		case errors.Is(err, auth.ErrInvalidToken):
			webDAVChallenge(w, "invalid credentials")
		case errors.Is(err, errPATRevoked), errors.Is(err, errPATExpired):
			webDAVChallenge(w, err.Error())
		case err != nil:
			http.Error(w, "internal server error", http.StatusInternalServerError)
		default:
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
		}
	})
}

func webDAVChallenge(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", webDAVRealm)
	http.Error(w, message, http.StatusUnauthorized)
}
