package middleware

import (
	"context"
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

		user, scope, err := a.patUser(r.Context(), token, email)
		switch {
		case errors.Is(err, auth.ErrInvalidToken):
			webDAVChallenge(w, "invalid credentials")
		case errors.Is(err, errPATRevoked), errors.Is(err, errPATExpired):
			webDAVChallenge(w, err.Error())
		case err != nil:
			http.Error(w, "internal server error", http.StatusInternalServerError)
		case scope.ReadOnly && !isSafeMethod(r.Method) && r.Method != "PROPFIND":
			http.Error(w, "token is read-only", http.StatusForbidden)
		default:
			ctx := context.WithValue(WithUser(r.Context(), user), patScopeKey, scope)
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}

func webDAVChallenge(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", webDAVRealm)
	http.Error(w, message, http.StatusUnauthorized)
}
