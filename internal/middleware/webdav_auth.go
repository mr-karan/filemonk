package middleware

import (
	"net/http"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/repository"
)

const webDAVRealm = `Basic realm="FileMonk WebDAV", charset="UTF-8"`

// WebDAVAuth returns a middleware that authenticates WebDAV requests via HTTP
// Basic auth where the username is the user's email and the password is a
// Personal Access Token (PAT) with the "fm_pat_" prefix.
//
// On success the authenticated *model.User is stored in the request context
// via WithUser so that downstream middleware (e.g. LoadProject) can use it.
// On failure it responds with 401 and a WWW-Authenticate header.
func WebDAVAuth(userRepo *repository.UserRepository, patRepo *repository.PersonalAccessTokenRepository) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			email, token, ok := r.BasicAuth()
			if !ok || email == "" || token == "" {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}

			// Token must carry the PAT prefix.
			if !strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
				return
			}

			pat, err := patRepo.GetByToken(r.Context(), token)
			if err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			if pat == nil {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
				return
			}

			// Reject revoked or expired tokens.
			if pat.RevokedAt != nil {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "token has been revoked", http.StatusUnauthorized)
				return
			}
			if pat.ExpiresAt != nil && time.Now().After(*pat.ExpiresAt) {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "token has expired", http.StatusUnauthorized)
				return
			}

			// Resolve the owner of the PAT.
			user, err := userRepo.GetByID(r.Context(), pat.UserID)
			if err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			if user == nil {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
				return
			}

			// The Basic auth username must match the PAT owner's email.
			if !strings.EqualFold(user.Email, email) {
				w.Header().Set("WWW-Authenticate", webDAVRealm)
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
				return
			}

			// Best-effort: update last-used timestamp without blocking the request.
			touchPATLastUsed(patRepo, pat.ID)

			ctx := WithUser(r.Context(), user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
