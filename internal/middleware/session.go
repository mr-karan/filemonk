package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/mr-karan/filemonk/internal/auth"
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

// SetSession writes the access and refresh cookies for a signed-in user.
//
// Cookies are HttpOnly so page scripts can't read the JWT, and SameSite=Lax
// so ordinary top-level navigations still carry them. Secure is set whenever
// the deployment is served over HTTPS.
//
// SameSite=Lax is also what makes cookie auth safe for the JSON API: the
// browser withholds these cookies from cross-site POST/PUT/DELETE, so a
// third-party page cannot drive state-changing calls as the signed-in user.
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

// ClearSession expires both session cookies.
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

// SessionAuth authenticates HTML page requests from the session cookie.
//
// It differs from BearerAuth in two ways: an expired access token is silently
// renewed from the refresh cookie rather than failing, and an unauthenticated
// request is redirected to the login page instead of getting a JSON 401.
func SessionAuth(jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, tokenRepo *repository.TokenRepository, baseURL string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := userFromSession(r, jwtMgr, userRepo)

			// Access token missing or expired: try to spend the refresh token.
			if user == nil {
				var err error
				user, err = renewSession(w, r, jwtMgr, userRepo, tokenRepo, baseURL)
				if errors.Is(err, repository.ErrRefreshTokenRotating) {
					w.Header().Set("Retry-After", "1")
					http.Error(w, "session refresh already in progress", http.StatusConflict)
					return
				}
				if err != nil || user == nil {
					redirectToLogin(w, r)
					return
				}
			}

			ctx := context.WithValue(r.Context(), UserContextKey, user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// OptionalSessionAuth loads the user when a session exists but never redirects.
// It renews an expired access cookie from the refresh cookie just like a
// protected page does. Without that second step a still-signed-in person turns
// anonymous only on public pages — and, in particular, sees the login form
// when their short-lived access cookie expires.
func OptionalSessionAuth(jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, tokenRepo *repository.TokenRepository, baseURL string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := userFromSession(r, jwtMgr, userRepo)
			if user == nil {
				// Optional means a failed refresh degrades to anonymous rather than
				// failing a page that is public by design.
				user, _ = renewSession(w, r, jwtMgr, userRepo, tokenRepo, baseURL)
			}
			if user != nil {
				r = r.WithContext(context.WithValue(r.Context(), UserContextKey, user))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// userFromSession validates the access cookie and loads its user.
func userFromSession(r *http.Request, jwtMgr *auth.JWTManager, userRepo *repository.UserRepository) *model.User {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}

	claims, err := jwtMgr.ValidateAccessToken(c.Value)
	if err != nil {
		return nil
	}

	user, err := userRepo.GetByID(r.Context(), claims.UserID)
	if err != nil {
		return nil
	}

	return user
}

// renewSession exchanges a valid refresh cookie for a fresh access token and
// rewrites the access cookie, so a signed-in user is never bounced to the
// login page merely because their 15-minute JWT lapsed.
func renewSession(w http.ResponseWriter, r *http.Request, jwtMgr *auth.JWTManager, userRepo *repository.UserRepository, tokenRepo *repository.TokenRepository, baseURL string) (*model.User, error) {
	if tokenRepo == nil {
		return nil, nil
	}

	c, err := r.Cookie(RefreshCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}

	rotation, err := tokenRepo.RotateOrJoin(r.Context(), c.Value, jwtMgr.GenerateRefreshToken)
	if err != nil {
		if errors.Is(err, repository.ErrRefreshTokenRotating) {
			return nil, err
		}
		if !errors.Is(err, repository.ErrInvalidRefreshToken) && !errors.Is(err, repository.ErrRefreshTokenReplay) {
			return nil, err
		}
		// The refresh token is spent, revoked or bogus; drop the cookies so
		// the browser stops sending them.
		ClearSession(w, baseURL)
		return nil, nil
	}

	user, err := userRepo.GetByID(r.Context(), rotation.Stored.UserID)
	if err != nil || user == nil {
		ClearSession(w, baseURL)
		return nil, err
	}

	accessToken, err := jwtMgr.GenerateAccessToken(user)
	if err != nil {
		return nil, err
	}

	SetSession(w, baseURL, accessToken, rotation.Token, jwtMgr.GetAccessExpiry(), time.Until(rotation.ExpiresAt))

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
