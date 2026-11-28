package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/repository"
)

type AuthMiddleware struct {
	JWTManager *auth.JWTManager
	UserRepo   *repository.UserRepository
	PATRepo    *repository.PersonalAccessTokenRepository
	patUsage   *patUsageTracker
}

func NewAuthMiddleware(jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, patRepo *repository.PersonalAccessTokenRepository) *AuthMiddleware {
	return &AuthMiddleware{
		JWTManager: jwtMgr,
		UserRepo:   userRepo,
		PATRepo:    patRepo,
		patUsage:   newPATUsageTracker(),
	}
}

func (m *AuthMiddleware) Authenticate(next http.Handler) http.Handler {
	return bearerAuth(m.JWTManager, m.UserRepo, m.PATRepo, m.patUsage)(next)
}

func (m *AuthMiddleware) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := GetUserFromContext(r.Context())
		if user == nil || !user.IsAdmin {
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// BearerAuth returns a middleware that validates a JWT Bearer token and loads
// the corresponding user into the request context.
// Routes that require authentication must use this middleware.
// Routes that allow unauthenticated access (e.g. share links) should not.
func BearerAuth(jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, patRepo *repository.PersonalAccessTokenRepository) func(http.Handler) http.Handler {
	return bearerAuth(jwtMgr, userRepo, patRepo, newPATUsageTracker())
}

func bearerAuth(jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, patRepo *repository.PersonalAccessTokenRepository, usage *patUsageTracker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := extractBearerToken(r)
			if token == "" {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}

			if strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
				if patRepo != nil {
					pat, patErr := patRepo.GetByToken(r.Context(), token)
					if patErr == nil && pat != nil && pat.RevokedAt == nil && (pat.ExpiresAt == nil || pat.ExpiresAt.After(time.Now())) {
						user, userErr := userRepo.GetByID(r.Context(), pat.UserID)
						if userErr == nil && user != nil {
							touchPATLastUsed(r.Context(), patRepo, usage, pat.ID)
							ctx := context.WithValue(r.Context(), UserContextKey, user)
							next.ServeHTTP(w, r.WithContext(ctx))
							return
						}
					}
				}
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}

			claims, err := jwtMgr.ValidateAccessToken(token)
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}

			user, err := userRepo.GetByID(r.Context(), claims.UserID)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal server error")
				return
			}
			if user == nil {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}

			ctx := context.WithValue(r.Context(), UserContextKey, user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

const (
	patLastUsedInterval = 5 * time.Minute
	patUsageMaxEntries  = 4096
)

// patUsageTracker coalesces last-used writes. A busy PAT is still recorded
// promptly enough for auditing, while it cannot create a goroutine and SQL
// update for every request. The fixed entry cap is deliberately fail-open for
// bookkeeping: authentication must not retain unbounded state because someone
// creates many short-lived tokens.
type patUsageTracker struct {
	mu   sync.Mutex
	seen map[uuid.UUID]time.Time
	ring []uuid.UUID
	next int
}

func newPATUsageTracker() *patUsageTracker {
	return &patUsageTracker{
		seen: make(map[uuid.UUID]time.Time, patUsageMaxEntries),
		ring: make([]uuid.UUID, patUsageMaxEntries),
	}
}

func (t *patUsageTracker) shouldTouch(id uuid.UUID, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if last, ok := t.seen[id]; ok {
		if now.Sub(last) < patLastUsedInterval {
			return false
		}
		t.seen[id] = now
		return true
	}
	if len(t.seen) == patUsageMaxEntries {
		delete(t.seen, t.ring[t.next])
	}
	t.seen[id] = now
	t.ring[t.next] = id
	t.next = (t.next + 1) % len(t.ring)
	return true
}

func touchPATLastUsed(ctx context.Context, repo *repository.PersonalAccessTokenRepository, usage *patUsageTracker, id uuid.UUID) {
	if !usage.shouldTouch(id, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = repo.TouchLastUsed(ctx, id)
}

// extractBearerToken returns the caller's access token.
//
// The Authorization header wins so API clients and PATs are unaffected. It
// falls back to the session cookie set by the server-rendered login, which is
// what lets page scripts call the JSON API without holding a token in JS.
func extractBearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if header != "" {
		const prefix = "Bearer "
		if !strings.HasPrefix(header, prefix) {
			return ""
		}
		return strings.TrimSpace(header[len(prefix):])
	}

	if c, err := r.Cookie(SessionCookie); err == nil {
		return c.Value
	}

	return ""
}
