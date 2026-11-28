package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type Authenticator struct {
	jwtManager *auth.JWTManager
	userRepo   *repository.UserRepository
	patRepo    *repository.PersonalAccessTokenRepository
	patUsage   *patUsageTracker
}

func NewAuthenticator(jwtManager *auth.JWTManager, users *repository.UserRepository, pats *repository.PersonalAccessTokenRepository) *Authenticator {
	return &Authenticator{jwtManager: jwtManager, userRepo: users, patRepo: pats, patUsage: newPATUsageTracker()}
}

func (a *Authenticator) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := extractBearerToken(r)
		var user *model.User
		var err error
		if r.Header.Get("Authorization") != "" && strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
			user, err = a.patUser(r.Context(), token, "")
		} else if token != "" {
			user, err = a.accessUser(r.Context(), token)
		}
		if err != nil && !errors.Is(err, auth.ErrInvalidToken) && !errors.Is(err, errPATRevoked) && !errors.Is(err, errPATExpired) {
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if user == nil {
			if r.Header.Get("Authorization") == "" {
				if refresh, err := r.Cookie(RefreshCookie); err == nil && refresh.Value != "" {
					w.Header().Set("X-FileMonk-Session", "expired")
				}
			}
			httpx.Error(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
	})
}

func (a *Authenticator) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := GetUserFromContext(r.Context())
		if user == nil || !user.IsAdmin {
			httpx.Error(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Authenticator) accessUser(ctx context.Context, token string) (*model.User, error) {
	claims, err := a.jwtManager.ValidateAccessToken(token)
	if err != nil {
		return nil, err
	}
	return a.activeUser(ctx, claims.UserID)
}

func (a *Authenticator) activeUser(ctx context.Context, id uuid.UUID) (*model.User, error) {
	user, err := a.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load active account: %w", err)
	}
	return user, nil
}

var (
	errPATRevoked = errors.New("token has been revoked")
	errPATExpired = errors.New("token has expired")
)

func (a *Authenticator) patUser(ctx context.Context, token, email string) (*model.User, error) {
	if a.patRepo == nil || !strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
		return nil, auth.ErrInvalidToken
	}
	pat, err := a.patRepo.GetByToken(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("load personal access token: %w", err)
	}
	switch {
	case pat == nil:
		return nil, auth.ErrInvalidToken
	case pat.RevokedAt != nil:
		return nil, errPATRevoked
	case pat.ExpiresAt != nil && !pat.ExpiresAt.After(time.Now()):
		return nil, errPATExpired
	}

	user, err := a.activeUser(ctx, pat.UserID)
	if err != nil {
		return nil, err
	}
	if user == nil || (email != "" && !strings.EqualFold(user.Email, email)) {
		return nil, auth.ErrInvalidToken
	}

	a.touchPATLastUsed(ctx, pat.ID)
	return user, nil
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

func (a *Authenticator) touchPATLastUsed(ctx context.Context, id uuid.UUID) {
	if !a.patUsage.shouldTouch(id, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = a.patRepo.TouchLastUsed(ctx, id)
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
