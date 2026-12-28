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
	apps       *repository.ConnectedAppRepository
	sessions   *repository.TokenRepository
	baseURL    string
}

func NewAuthenticator(jwtManager *auth.JWTManager, users *repository.UserRepository, pats *repository.PersonalAccessTokenRepository, apps *repository.ConnectedAppRepository, sessions *repository.TokenRepository, baseURL string) *Authenticator {
	return &Authenticator{
		jwtManager: jwtManager, userRepo: users, patRepo: pats, patUsage: newPATUsageTracker(),
		apps:     apps,
		sessions: sessions, baseURL: baseURL,
	}
}

func (a *Authenticator) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		var user *model.User
		var scope *authenticatedPAT
		var err error
		if header == "" {
			user, err = a.cookieUser(r)
			// Native downloads and previews cannot run the script retry.
			if err == nil && user == nil && canRenewSessionInPlace(r) {
				user, err = a.renewSession(w, r)
			}
		} else if bearer, ok := strings.CutPrefix(header, "Bearer "); ok {
			token := strings.TrimSpace(bearer)
			if strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
				user, scope, err = a.patUser(r.Context(), token, "")
			} else {
				user, err = a.accessUser(r.Context(), token)
			}
		}
		if errors.Is(err, repository.ErrRefreshTokenRotating) {
			w.Header().Set("Retry-After", "1")
			httpx.Error(w, http.StatusConflict, "session refresh already in progress")
			return
		}
		if err != nil && !errors.Is(err, auth.ErrInvalidToken) && !errors.Is(err, errPATRevoked) && !errors.Is(err, errPATExpired) {
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if user == nil {
			if header == "" {
				if refresh, err := r.Cookie(RefreshCookie); err == nil && refresh.Value != "" {
					w.Header().Set("X-FileMonk-Session", "expired")
				}
			}
			httpx.Error(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := WithUser(r.Context(), user)
		if scope != nil {
			if scope.ReadOnly && !isSafeMethod(r.Method) {
				httpx.Error(w, http.StatusForbidden, "token is read-only")
				return
			}
			ctx = context.WithValue(ctx, patScopeKey, scope)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func canRenewSessionInPlace(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if r.Header.Get("Sec-Fetch-Mode") == "navigate" {
		return true
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "image", "video", "audio":
		return true
	default:
		return false
	}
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

// RequireAccountAuth protects credentials from being changed with a PAT.
func RequireAccountAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if patScope(r.Context()) != nil {
			httpx.Error(w, http.StatusForbidden, "sign in to manage credentials")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireWritablePAT gates endpoints whose safe methods can finish a write.
func RequireWritablePAT(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scope := patScope(r.Context()); scope != nil && scope.ReadOnly {
			httpx.Error(w, http.StatusForbidden, "token is read-only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireUnrestrictedPAT gates routes that are not tied to one project.
func RequireUnrestrictedPAT(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scope := patScope(r.Context()); scope != nil && scope.ProjectID != nil {
			httpx.Error(w, http.StatusForbidden, "token is limited to its project")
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
	user, err := a.activeUser(ctx, claims.UserID)
	if err != nil || user == nil {
		return nil, err
	}
	if user.PasswordVersion != claims.PasswordVersion {
		return nil, auth.ErrInvalidToken
	}
	return user, nil
}

func (a *Authenticator) activeUser(ctx context.Context, id uuid.UUID) (*model.User, error) {
	user, err := a.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load active account: %w", err)
	}
	if user != nil && user.DeactivatedAt != nil {
		return nil, nil
	}
	return user, nil
}

var (
	errPATRevoked = errors.New("token has been revoked")
	errPATExpired = errors.New("token has expired")
)

func (a *Authenticator) patUser(ctx context.Context, token, email string) (*model.User, *authenticatedPAT, error) {
	if a.patRepo == nil || !strings.HasPrefix(token, repository.PersonalAccessTokenPrefix) {
		return nil, nil, auth.ErrInvalidToken
	}
	pat, err := a.patRepo.GetByToken(ctx, token)
	if err != nil {
		return nil, nil, fmt.Errorf("load personal access token: %w", err)
	}
	return a.patOwner(ctx, pat, email)
}

// patOwner returns the account behind a usable token.
func (a *Authenticator) patOwner(ctx context.Context, pat *model.PersonalAccessToken, email string) (*model.User, *authenticatedPAT, error) {
	if pat == nil {
		return nil, nil, auth.ErrInvalidToken
	}
	switch pat.Status() {
	case model.TokenRevoked:
		return nil, nil, errPATRevoked
	case model.TokenExpired:
		return nil, nil, errPATExpired
	}

	user, err := a.activeUser(ctx, pat.UserID)
	if err != nil {
		return nil, nil, err
	}
	if user == nil || (email != "" && !strings.EqualFold(user.Email, email)) {
		return nil, nil, auth.ErrInvalidToken
	}

	a.touchLastUsed(ctx, pat.ID, a.patRepo.TouchLastUsed)
	user.IsAdmin = user.IsAdmin && pat.Admin
	return user, &authenticatedPAT{PATScope: pat.PATScope, ID: pat.ID}, nil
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

func (a *Authenticator) touchLastUsed(ctx context.Context, id uuid.UUID, touch func(context.Context, uuid.UUID) error) {
	if !a.patUsage.shouldTouch(id, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = touch(ctx, id)
}
