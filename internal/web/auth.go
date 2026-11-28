package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
)

// loginView is the data for the sign-in page.
type loginView struct {
	View
	// Next is where to send the user after a successful sign-in.
	Next string
	// Error is shown above the form after a failed attempt.
	Error string
	// Email is echoed back so a failed attempt doesn't clear the field.
	Email string
	// PasswordResetAvailable is whether to offer "forgot password?".
	//
	// It depends on there being a relay: without one, nothing can be
	// delivered, and offering a reset that silently goes nowhere is worse than
	// not offering one. Where mail is not configured, an administrator
	// re-inviting is the way back in.
	PasswordResetAvailable bool
}

// LoginPage renders the sign-in form.
func (s *Server) LoginPage(w http.ResponseWriter, r *http.Request) {
	// Already signed in: skip the form.
	if user := middleware.GetUserFromContext(r.Context()); user != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	data := loginView{
		View:                   View{Title: "Sign in", PageID: "login"},
		Next:                   safeNext(r.URL.Query().Get("next")),
		PasswordResetAvailable: s.mail != nil && s.mail.Configured(r.Context()),
	}

	s.render(w, r, "page-login", data)
}

// LoginSubmit verifies credentials and starts a session.
//
// This posts a plain HTML form rather than calling the JSON API, so sign-in
// works before any JavaScript has run.
func (s *Server) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	if user := middleware.GetUserFromContext(r.Context()); user != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Bad request", "The sign-in form could not be read.")
		return
	}

	var (
		email    = strings.TrimSpace(r.PostFormValue("email"))
		password = r.PostFormValue("password")
		next     = safeNext(r.PostFormValue("next"))
	)

	fail := func(msg string) {
		data := loginView{
			View:  View{Title: "Sign in", PageID: "login"},
			Next:  next,
			Error: msg,
			Email: email,
			// Set here too, and this is the path that matters: somebody who
			// has just been told their password is wrong is exactly who is
			// looking for the reset link.
			PasswordResetAvailable: s.mail != nil && s.mail.Configured(r.Context()),
		}
		if err := s.renderer.HTML(w, http.StatusUnauthorized, "page-login", data); err != nil {
			s.logger.Error("failed to render login page", "error", err)
		}
	}

	if email == "" || password == "" {
		fail("Enter your email and password.")
		return
	}

	user, err := s.userRepo.GetByEmail(r.Context(), email)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	// Checked without charging, and charged only on the failure paths below —
	// see spendAttempt on the JSON handler for why success must not count.
	clientIP := middleware.ClientIPFromContext(r.Context())
	if !s.loginAttempts.Permitted(clientIP) {
		fail("Too many attempts. Try again shortly.")
		return
	}

	// Same message whether the account is missing, has no password, or the
	// password is wrong — and the same cost, or the timing tells them apart
	// even though the words do not. See auth.EqualiseLoginTiming.
	if user == nil || user.PasswordHash == "" {
		auth.EqualiseLoginTiming(password)
		s.loginAttempts.Record(clientIP)
		fail("Incorrect email or password.")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		s.loginAttempts.Record(clientIP)
		fail("Incorrect email or password.")
		return
	}

	accessToken, err := s.jwtManager.GenerateAccessToken(user)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	refreshToken, expiresAt, err := s.jwtManager.GenerateRefreshToken()
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	// Fenced against a password reset committing between the check above and
	// this insert — see CreateForPasswordLogin.
	_, err = s.tokenRepo.CreateForPasswordLogin(r.Context(), user.ID, refreshToken, expiresAt, user.PasswordHash)
	if errors.Is(err, repository.ErrPasswordChanged) {
		s.loginAttempts.Record(clientIP)
		fail("Incorrect email or password.")
		return
	}
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	middleware.SetSession(w, s.baseURL, accessToken, refreshToken,
		s.jwtManager.GetAccessExpiry(), time.Until(expiresAt))

	http.Redirect(w, r, next, http.StatusSeeOther)
}

// Logout revokes the refresh token and clears the session cookies.
func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(middleware.RefreshCookie); err == nil && c.Value != "" {
		if err := s.tokenRepo.Revoke(r.Context(), c.Value); err != nil {
			// A token that can't be revoked is still cleared client-side;
			// log it and carry on so sign-out never appears to fail.
			s.logger.Warn("failed to revoke refresh token on logout", "error", err)
		}
	}

	middleware.ClearSession(w, s.baseURL)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// safeNext sanitises the post-login redirect target. Only same-site absolute
// paths are honoured, so the parameter can't be used for open redirects.
func safeNext(next string) string {
	if next == "" {
		return "/"
	}

	// Reject anything that isn't a plain rooted path: absolute URLs,
	// protocol-relative "//evil.com", and anything with a host.
	//
	// Backslashes are rejected outright. Browsers normalise "\" to "/" in a
	// Location header, so "/\evil.com" would leave here looking like a local
	// path and arrive as protocol-relative "//evil.com".
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}

	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}

	return u.RequestURI()
}
