package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// Session cookie names. The access cookie is short-lived and carries the JWT;
// the refresh cookie is long-lived and scoped so it is only sent to the
// endpoints that can spend it.
const (
	SessionCookie = "fm_session"
	RefreshCookie = "fm_refresh"
)

// SetSession uses HttpOnly so scripts cannot read the JWT. SameSite=Lax still
// allows ordinary top-level navigation. CSRF middleware separately checks the
// origin of unsafe requests.
func SetSession(w http.ResponseWriter, baseURL, accessToken, refreshToken string, accessTTL, refreshTTL time.Duration) {
	secure := isHTTPS(baseURL)

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    accessToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(accessTTL.Seconds()),
	})

	if refreshToken != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     RefreshCookie,
			Value:    refreshToken,
			Path:     "/",
			HttpOnly: true,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(refreshTTL.Seconds()),
		})
	}
}

func ClearSession(w http.ResponseWriter, baseURL string) {
	secure := isHTTPS(baseURL)

	for _, name := range []string{SessionCookie, RefreshCookie} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
	}
}

// SessionAuth loads an HTML session and renews it if the access cookie has
// expired. Public routes can use the same flow with an optional session.
func (a *Authenticator) SessionAuth(tokenRepo *repository.TokenRepository, baseURL string, optional bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, err := a.cookieUser(r)
			if err == nil && user == nil {
				user, err = a.renewSession(w, r, tokenRepo, baseURL)
			}
			if !optional && errors.Is(err, repository.ErrRefreshTokenRotating) {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "session refresh already in progress", http.StatusConflict)
				return
			}
			if !optional && err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			if !optional && user == nil {
				redirectToLogin(w, r)
				return
			}

			if user != nil {
				r = r.WithContext(WithUser(r.Context(), user))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RefreshSession lets same-origin page scripts renew a session before retrying
// a request that authentication rejected. The route must run behind CSRF.
func (a *Authenticator) RefreshSession(tokens *repository.TokenRepository, baseURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, err := a.cookieUser(r)
		if err == nil && user == nil {
			user, err = a.renewSession(w, r, tokens, baseURL)
		}
		switch {
		case errors.Is(err, repository.ErrRefreshTokenRotating):
			w.Header().Set("Retry-After", "1")
			httpx.Error(w, http.StatusConflict, "session refresh already in progress")
		case err != nil:
			httpx.Error(w, http.StatusInternalServerError, "failed to renew session")
		case user == nil:
			httpx.Error(w, http.StatusUnauthorized, "session expired")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

func (a *Authenticator) cookieUser(r *http.Request) (*model.User, error) {
	cookie, err := r.Cookie(SessionCookie)
	if a == nil || err != nil || cookie.Value == "" {
		return nil, nil
	}
	user, err := a.accessUser(r.Context(), cookie.Value)
	if errors.Is(err, auth.ErrInvalidToken) {
		return nil, nil
	}
	return user, err
}

// renewSession exchanges a valid refresh cookie for a fresh access token and
// rewrites the access cookie, so a signed-in user is never bounced to the
// login page merely because their access token expired.
func (a *Authenticator) renewSession(w http.ResponseWriter, r *http.Request, tokenRepo *repository.TokenRepository, baseURL string) (*model.User, error) {
	if a == nil || tokenRepo == nil {
		return nil, nil
	}

	c, err := r.Cookie(RefreshCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}

	// Load the account and prepare its access token before spending the refresh
	// token. A failed lookup must leave the browser able to retry with its cookie.
	userID, err := tokenRepo.RefreshUserID(r.Context(), c.Value)
	if errors.Is(err, repository.ErrInvalidRefreshToken) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load session refresh token: %w", err)
	}
	user, err := a.activeUser(r.Context(), userID)
	if err != nil || user == nil {
		return nil, err
	}
	accessToken, err := a.jwtManager.GenerateAccessToken(user)
	if err != nil {
		return nil, fmt.Errorf("generate session access token: %w", err)
	}

	rotation, err := tokenRepo.RotateOrJoin(r.Context(), c.Value, a.jwtManager.GenerateRefreshToken)
	if err != nil {
		if errors.Is(err, repository.ErrRefreshTokenRotating) {
			return nil, err
		}
		if !errors.Is(err, repository.ErrInvalidRefreshToken) && !errors.Is(err, repository.ErrRefreshTokenReplay) {
			return nil, err
		}
		return nil, nil
	}

	SetSession(w, baseURL, accessToken, rotation.Token, a.jwtManager.GetAccessExpiry(), time.Until(rotation.ExpiresAt))

	return user, nil
}

// redirectToLogin sends the browser to the login page, preserving where the
// user was headed so they land there after signing in.
func redirectToLogin(w http.ResponseWriter, r *http.Request) {
	target := "/login"
	if r.Method == http.MethodGet && r.URL.Path != "/" {
		target += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}

	http.Redirect(w, r, target, http.StatusSeeOther)
}

func isHTTPS(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	return u.Scheme == "https"
}
