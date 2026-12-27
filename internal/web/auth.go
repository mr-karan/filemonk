package web

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/service"
)

type loginView struct {
	View
	Next     string
	Error    string
	SSOError bool
	// Notice replaces Error when nothing went wrong and the person has to wait.
	Notice        string
	Providers     []auth.ProviderInfo
	PasswordLogin bool
	// Email is echoed back so a failed attempt doesn't clear the field.
	Email                  string
	PasswordResetAvailable bool
}

var ssoErrorMessages = map[string]string{
	"domain_not_allowed": "Your email domain is not allowed on this instance.",
	"email_unverified":   "Your identity provider did not supply a verified email address. Verify it there and try again.",
	"no_account":         "There is no account for your address. Ask an administrator for an invitation.",
	"identity_conflict":  "This address already belongs to an account linked to a different identity. Ask an administrator.",
	"cancelled":          "Sign-in was cancelled.",
	"rate_limited":       "Too many attempts. Try again shortly.",
	"failed":             "Sign-in could not be completed. Try again.",
}

func (s *Server) LoginPage(w http.ResponseWriter, r *http.Request) {
	if user := middleware.GetUserFromContext(r.Context()); user != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	ssoCode := r.URL.Query().Get("sso_error")
	ssoMsg := ssoErrorMessages[ssoCode]
	notice := ""
	if ssoCode == "pending_approval" {
		notice = "Your account is waiting for an administrator to approve it."
	}
	passwordEnabled := s.deps.PasswordLogin.IsEnabled()
	data := loginView{
		View:                   s.page(r, "Sign in", "login"),
		Next:                   httpx.SafeNext(r.URL.Query().Get("next")),
		Error:                  ssoMsg,
		SSOError:               ssoMsg != "",
		Notice:                 notice,
		Providers:              s.deps.OIDCProviders,
		PasswordLogin:          passwordEnabled,
		PasswordResetAvailable: passwordEnabled && s.deps.Mail != nil && s.deps.Mail.Configured(r.Context()),
	}

	s.render(w, r, "page-login", data)
}

// LoginSubmit accepts a plain HTML form so sign-in works before JavaScript loads.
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
		next     = httpx.SafeNext(r.PostFormValue("next"))
	)

	failStatus := func(status int, msg string) {
		passwordEnabled := s.deps.PasswordLogin.IsEnabled()
		data := loginView{
			View:          s.page(r, "Sign in", "login"),
			Next:          next,
			Error:         msg,
			Email:         email,
			Providers:     s.deps.OIDCProviders,
			PasswordLogin: passwordEnabled,
			// Set here too, and this is the path that matters: somebody who
			// has just been told their password is wrong is exactly who is
			// looking for the reset link.
			PasswordResetAvailable: passwordEnabled && s.deps.Mail != nil && s.deps.Mail.Configured(r.Context()),
		}
		if err := s.renderer.HTML(w, status, "page-login", data); err != nil {
			s.deps.Logger.Error("failed to render login page", "error", err)
		}
	}
	fail := func(msg string) { failStatus(http.StatusUnauthorized, msg) }

	ip := middleware.ClientIPFromContext(r.Context())
	if !s.deps.PasswordLogin.Permitted(ip) {
		fail("Too many attempts. Try again shortly.")
		return
	}

	session, err := s.deps.PasswordLogin.SignIn(r.Context(), middleware.RequestFacts(r.Context()), email, password)
	switch {
	case errors.Is(err, service.ErrPasswordLoginDisabled):
		failStatus(http.StatusForbidden, err.Error())
		return
	case errors.Is(err, service.ErrLoginMissingCredentials):
		fail("Enter your email and password.")
		return
	case errors.Is(err, service.ErrLoginCredentials):
		fail("Incorrect email or password.")
		return
	case err != nil:
		s.handleError(w, r, err)
		return
	}

	middleware.SetSession(w, s.deps.BaseURL, session.Access, session.Refresh,
		s.deps.JWTManager.GetAccessExpiry(), time.Until(session.ExpiresAt))

	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(middleware.RefreshCookie); err == nil && c.Value != "" {
		if err := service.SignOut(r.Context(), s.deps.TokenRepo, s.deps.Audit, middleware.RequestFacts(r.Context()), c.Value); err != nil {
			// A token that can't be revoked is still cleared client-side;
			// log it and carry on so sign-out never appears to fail.
			s.deps.Logger.Warn("failed to revoke refresh token on logout", "error", err)
		}
	}

	middleware.ClearSession(w, s.deps.BaseURL)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
