package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
)

var (
	ErrLoginCredentials        = errors.New("invalid email or password")
	ErrLoginMissingCredentials = errors.New("email and password required")
	ErrPasswordLoginDisabled   = errors.New("password sign-in is disabled on this instance")
)

type PasswordLogin struct {
	Users    *repository.UserRepository
	Tokens   *repository.TokenRepository
	JWT      *auth.JWTManager
	Attempts *ratelimit.Limiter
	Audit    *AuditService
	// Enabled reports whether password sign-in is currently permitted.
	// A nil callback means enabled.
	Enabled func() bool
}

// IsEnabled reports whether password sign-in is permitted.
func (s PasswordLogin) IsEnabled() bool {
	return s.Enabled == nil || s.Enabled()
}

type PasswordSession struct {
	User      *model.User
	Access    string
	Refresh   string
	ExpiresAt time.Time
}

type LoginInternalError struct {
	Message string
	Cause   error
}

func (e *LoginInternalError) Error() string { return fmt.Sprintf("%s: %v", e.Message, e.Cause) }
func (e *LoginInternalError) Unwrap() error { return e.Cause }

// Permitted runs before credential parsing so rate-limited callers receive the
// same response regardless of request contents.
func (s PasswordLogin) Permitted(ip string) bool {
	if s.Attempts.Permitted(ip) {
		return true
	}
	metrics.AuthAttempts.WithLabelValues("password", "rate_limited").Inc()
	return false
}

func (s PasswordLogin) SignIn(ctx context.Context, facts model.RequestFacts, email, password string) (PasswordSession, error) {
	if !s.IsEnabled() {
		return PasswordSession{}, ErrPasswordLoginDisabled
	}
	if email == "" || password == "" {
		return PasswordSession{}, ErrLoginMissingCredentials
	}

	user, err := s.Users.GetByEmail(ctx, email)
	if err != nil {
		return PasswordSession{}, &LoginInternalError{"failed to get user", err}
	}
	fail := func() (PasswordSession, error) {
		s.Attempts.Record(facts.IPAddress)
		metrics.AuthAttempts.WithLabelValues("password", "failure").Inc()
		return PasswordSession{}, ErrLoginCredentials
	}
	if user == nil || user.DeactivatedAt != nil || user.PasswordHash == "" {
		auth.EqualiseLoginTiming(password)
		return fail()
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return fail()
	}

	metrics.AuthAttempts.WithLabelValues("password", "success").Inc()
	access, err := s.JWT.GenerateAccessToken(user)
	if err != nil {
		return PasswordSession{}, &LoginInternalError{"failed to generate access token", err}
	}
	refresh, expiry, err := s.JWT.GenerateRefreshToken()
	if err != nil {
		return PasswordSession{}, &LoginInternalError{"failed to generate refresh token", err}
	}

	// Reject a password reset that committed between verification and issuance.
	token, err := s.Tokens.Create(ctx, user.ID, refresh, expiry, &user.PasswordHash)
	if errors.Is(err, repository.ErrPasswordChanged) {
		return fail()
	}
	if err != nil {
		return PasswordSession{}, &LoginInternalError{"failed to store refresh token", err}
	}
	user.LastSignInAt = &token.CreatedAt
	s.Audit.Log(facts, AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       model.AuditUserPasswordLogin,
		ResourceType: "user",
		ResourceID:   user.ID,
	})
	return PasswordSession{User: user, Access: access, Refresh: refresh, ExpiresAt: expiry}, nil
}
