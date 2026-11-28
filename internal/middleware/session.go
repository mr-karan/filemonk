package middleware

import (
	"errors"
	"net/http"
	"net/url"
	"time"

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

// SessionAuth loads an HTML session and renews it if the access cookie has
// expired. Public routes can use the same flow with an optional session.
func (a *Authenticator) SessionAuth(tokenRepo *repository.TokenRepository, baseURL string, optional bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var user *model.User
			if cookie, err := r.Cookie(SessionCookie); a != nil && err == nil && cookie.Value != "" {
				user, _ = a.accessUser(r.Context(), cookie.Value)
			}

			if user == nil {
				var err error
				user, err = a.renewSession(w, r, tokenRepo, baseURL)
				if !optional && errors.Is(err, repository.ErrRefreshTokenRotating) {
					w.Header().Set("Retry-After", "1")
					http.Error(w, "session refresh already in progress", http.StatusConflict)
					return
				}
				if !optional && (err != nil || user == nil) {
					redirectToLogin(w, r)
					return
				}
			}

			if user != nil {
				r = r.WithContext(WithUser(r.Context(), user))
			}
			next.ServeHTTP(w, r)
		})
	}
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

	rotation, err := tokenRepo.RotateOrJoin(r.Context(), c.Value, a.jwtManager.GenerateRefreshToken)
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

	user, err := a.activeUser(r.Context(), rotation.Stored.UserID)
	if err != nil || user == nil {
		ClearSession(w, baseURL)
		return nil, err
	}

	accessToken, err := a.jwtManager.GenerateAccessToken(user)
	if err != nil {
		return nil, err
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
