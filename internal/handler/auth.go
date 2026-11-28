package handler

import (
	"context"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

var oauthHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
}

type AuthHandler struct {
	oidcManager  *auth.OIDCManager
	jwtManager   *auth.JWTManager
	userRepo     *repository.UserRepository
	tokenRepo    *repository.TokenRepository
	auditService *service.AuditService
	baseURL      string

	allowOIDCRegistration bool

	// Without a limit, one unauthenticated caller can tie up CPU with bcrypt
	// comparisons by repeatedly guessing passwords.
	//
	// In memory, so it resets on restart and is per-instance. At this size
	// that is the right trade: a durable counter is a database write on the
	// hottest anonymous path, and there is one instance.
	//
	// The address comes from middleware.ClientIPFromContext, which is only
	// truthful when server.trusted_proxies names the proxies in front. Get
	// that wrong behind Cloudflare and every request keys on a Cloudflare
	// address, turning this into one shared bucket for the internet.
	passwordLogin service.PasswordLogin

	// Reset requests use a separate IP allowance so they cannot lock out sign-ins.
	resetAttempts *ratelimit.Limiter
	// A per-account cooldown bounds mail even when requests come from many IPs.
	resetCooldown *ratelimit.Limiter
	resetRequests chan passwordResetJob
	cancelResets  context.CancelFunc
	resetsDone    chan struct{}

	// mail is nil when the instance has no relay. Everything that uses it
	// checks first: mail is a convenience here, never a dependency — an
	// invitation is a link on screen whether or not it can also be delivered.
	mail   *service.MailService
	logger *slog.Logger
}

func NewAuthHandler(
	oidcManager *auth.OIDCManager,
	allowOIDCRegistration bool,
	jwtManager *auth.JWTManager,
	userRepo *repository.UserRepository,
	tokenRepo *repository.TokenRepository,
	auditService *service.AuditService,
	baseURL string,
	// The HTML form and JSON endpoint share the same password login service.
	passwordLogin service.PasswordLogin,
	resetAttempts *ratelimit.Limiter,
	resetCooldown *ratelimit.Limiter,
	mailService *service.MailService,
	logger *slog.Logger,
) *AuthHandler {
	ctx, cancel := context.WithCancel(context.Background())
	h := &AuthHandler{
		passwordLogin:         passwordLogin,
		resetAttempts:         resetAttempts,
		resetCooldown:         resetCooldown,
		resetRequests:         make(chan passwordResetJob, resetQueueDepth),
		cancelResets:          cancel,
		resetsDone:            make(chan struct{}),
		mail:                  mailService,
		logger:                logger.With("component", "auth_handler"),
		oidcManager:           oidcManager,
		allowOIDCRegistration: allowOIDCRegistration,
		jwtManager:            jwtManager,
		userRepo:              userRepo,
		tokenRepo:             tokenRepo,
		auditService:          auditService,
		baseURL:               baseURL,
	}
	go h.runPasswordResets(ctx)
	return h
}

// Close stops reset work and waits for the worker to release its dependencies.
func (h *AuthHandler) Close() {
	h.cancelResets()
	<-h.resetsDone
}

// Deliberately the same 429 for every anonymous auth endpoint: which one they
// tripped is not information worth giving away.
func (h *AuthHandler) throttled(w http.ResponseWriter, r *http.Request, method string) bool {
	if h.passwordLogin.Attempts.Permitted(middleware.ClientIPFromContext(r.Context())) {
		return false
	}
	// Counted, because otherwise being throttled is invisible: the only trace
	// is an absence of successes, which looks the same as nobody trying. That
	// matters most in the failure this limiter can cause itself — behind a
	// proxy the instance does not trust, every caller shares one allowance and
	// the whole instance locks out, with no metric that says why.
	metrics.AuthAttempts.WithLabelValues(method, "rate_limited").Inc()
	TooManyRequests(w, "too many attempts, try again shortly")
	return true
}

// Charging successful sign-ins would make the ceiling scale with how
// busy the instance is rather than with how much guessing is going on: behind a
// company's egress address or a NAT, every colleague is the same key, so twenty
// people signing in one morning would exhaust an allowance sized for one
// attacker — and the people locked out would be the ones with the right
// password.
func (h *AuthHandler) spendAttempt(r *http.Request) {
	h.passwordLogin.Attempts.Record(middleware.ClientIPFromContext(r.Context()))
}

func (h *AuthHandler) RegisterRoutes(r chi.Router) {
	r.Get("/providers", h.ListProviders)
	r.Post("/login", h.LoginWithPassword)
	r.Post("/invite/redeem", h.RedeemInvite)
	r.Post("/password-reset/request", h.RequestPasswordReset)
	r.Get("/capabilities", h.AuthCapabilities)
	r.Post("/refresh", h.Refresh)
	r.Post("/logout", h.Logout)

	if h.oidcManager != nil {
		r.Get(auth.OIDCLoginPath+"/{provider}", h.Login)
		r.Get(auth.OIDCCallbackPath+"/{provider}", h.Callback)
	}
}

type ProviderInfo struct {
	Name     string `json:"name"`
	LoginURL string `json:"login_url"`
}

func (h *AuthHandler) ListProviders(w http.ResponseWriter, r *http.Request) {
	if h.oidcManager == nil {
		Success(w, []ProviderInfo{})
		return
	}

	providers := h.oidcManager.ListProviders()
	result := make([]ProviderInfo, 0, len(providers))

	for _, name := range providers {
		result = append(result, ProviderInfo{
			Name:     name,
			LoginURL: h.oidcManager.LoginURL(name),
		})
	}

	Success(w, result)
}

type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *AuthHandler) LoginWithPassword(w http.ResponseWriter, r *http.Request) {
	ip := middleware.ClientIPFromContext(r.Context())
	if !h.passwordLogin.Permitted(ip) {
		TooManyRequests(w, "too many attempts, try again shortly")
		return
	}

	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	session, err := h.passwordLogin.SignIn(r.Context(), ip, req.Email, req.Password)
	switch {
	case errors.Is(err, service.ErrLoginMissingCredentials):
		BadRequest(w, err.Error())
		return
	case errors.Is(err, service.ErrLoginCredentials):
		Unauthorized(w, err.Error())
		return
	case err != nil:
		var failure *service.LoginInternalError
		if errors.As(err, &failure) {
			InternalError(w, failure.Message)
			return
		}
		InternalError(w, "failed to sign in")
		return
	}

	Success(w, TokenResponse{
		AccessToken:  session.Access,
		RefreshToken: session.Refresh,
		ExpiresIn:    int(h.jwtManager.GetAccessExpiry().Seconds()),
		User:         session.User,
	})
}

type RedeemInviteRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// RedeemInvite accepts a single-use, expiring token as the credential for
// unauthenticated callers.
func (h *AuthHandler) RedeemInvite(w http.ResponseWriter, r *http.Request) {
	if h.throttled(w, r, "invite") {
		return
	}

	var req RedeemInviteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Token == "" || req.Password == "" {
		BadRequest(w, "token and password are required")
		return
	}
	if len(req.Password) < auth.MinPasswordLength {
		BadRequest(w, fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLength))
		return
	}
	if len(req.Password) > auth.MaxPasswordLength {
		BadRequest(w, fmt.Sprintf("password must be at most %d characters", auth.MaxPasswordLength))
		return
	}

	// A bogus invitation token must not trigger bcrypt on an unauthenticated
	// request.
	redeemable, err := h.userRepo.TokenRedeemable(r.Context(), req.Token)
	if err != nil {
		slog.ErrorContext(r.Context(), "failed to check invitation", "error", err)
	}
	if !redeemable {
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("invite", "failure").Inc()
		BadRequest(w, "this invitation is no longer valid")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		InternalError(w, "failed to hash password")
		return
	}

	user, purpose, err := h.userRepo.RedeemInvite(r.Context(), req.Token, string(hash))
	if err != nil {
		if errors.Is(err, repository.ErrInviteNotRedeemable) {
			h.spendAttempt(r)
			metrics.AuthAttempts.WithLabelValues("invite", "failure").Inc()
			// One answer for unknown, expired and spent. Telling them apart
			// only helps somebody who found a token and wants to know what
			// they have.
			BadRequest(w, "this invitation is no longer valid")
			return
		}
		InternalError(w, "failed to redeem invitation")
		return
	}
	if user == nil {
		InternalError(w, "failed to redeem invitation")
		return
	}

	metrics.AuthAttempts.WithLabelValues("invite", "success").Inc()

	// The invitee is the audit actor on this unauthenticated route. Keep
	// onboarding and password recovery distinct so administrators can
	// investigate a reported lost or stolen link.
	action := model.AuditUserInviteRedeem
	if purpose == repository.PurposePasswordReset {
		action = model.AuditUserPasswordResetCompleted
	}
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		ActorLabel:   user.Email,
		Action:       action,
		ResourceType: "user",
		ResourceID:   user.ID,
	})

	accessToken, refreshToken, expiresAt, err := h.issueTokens(r, user)
	if err != nil {
		InternalError(w, "invitation redeemed but sign-in failed, please log in")
		return
	}

	// The response remains useful to API clients, while the cookies complete
	// the browser flow the page promised: setting a password signs the person
	// in instead of sending them to type that new password a second time.
	middleware.SetSession(w, h.baseURL, accessToken, refreshToken,
		h.jwtManager.GetAccessExpiry(), time.Until(expiresAt))

	Success(w, TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    int(h.jwtManager.GetAccessExpiry().Seconds()),
		User:         user,
	})
}

func (h *AuthHandler) issueTokens(r *http.Request, user *model.User) (string, string, time.Time, error) {
	accessToken, err := h.jwtManager.GenerateAccessToken(user)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("failed to generate access token: %w", err)
	}

	refreshToken, expiresAt, err := h.jwtManager.GenerateRefreshToken()
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("failed to generate refresh token: %w", err)
	}

	storedToken, err := h.tokenRepo.Create(r.Context(), user.ID, refreshToken, expiresAt, nil)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("failed to store refresh token: %w", err)
	}
	user.LastSignInAt = &storedToken.CreatedAt

	return accessToken, refreshToken, expiresAt, nil
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	providerName := chi.URLParam(r, "provider")

	provider, ok := h.oidcManager.GetProvider(providerName)
	if !ok {
		NotFound(w, "provider not found")
		return
	}

	state, err := generateRandomStateE()
	if err != nil {
		InternalError(w, "failed to generate state")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		Secure:   strings.HasPrefix(h.baseURL, "https"),
		SameSite: http.SameSiteLaxMode,
	})

	authURL := provider.OAuth2Config.AuthCodeURL(state)
	http.Redirect(w, r, authURL, http.StatusTemporaryRedirect)
}

func (h *AuthHandler) Callback(w http.ResponseWriter, r *http.Request) {
	providerName := chi.URLParam(r, "provider")

	provider, ok := h.oidcManager.GetProvider(providerName)
	if !ok {
		BadRequest(w, "provider not found")
		return
	}

	stateCookie, err := r.Cookie("oauth_state")
	if err != nil {
		BadRequest(w, "missing state cookie")
		return
	}

	if r.URL.Query().Get("state") != stateCookie.Value {
		BadRequest(w, "state mismatch")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		errDesc := r.URL.Query().Get("error_description")
		BadRequest(w, fmt.Sprintf("OAuth error: %s - %s", errParam, errDesc))
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		BadRequest(w, "missing authorization code")
		return
	}

	token, err := provider.OAuth2Config.Exchange(r.Context(), code)
	if err != nil {
		InternalError(w, "failed to exchange code for token")
		return
	}

	userInfo, err := provider.GetUserInfo(r.Context(), token)
	if err != nil {
		if providerName == "github" {
			userInfo, err = h.getGitHubUserInfo(r.Context(), provider, token)
			if err != nil {
				InternalError(w, "failed to get user info")
				return
			}
		} else {
			InternalError(w, "failed to get user info")
			return
		}
	}
	// GitHub omits private addresses from /user. When that happens, use the
	// verified primary address from /user/emails. Without this fallback,
	// resolveOIDCUser rejects an account that GitHub can identify.
	if providerName == "github" && userInfo != nil && userInfo.Email == "" {
		if email, emailErr := h.getGitHubPrimaryEmail(r.Context(), token.AccessToken); emailErr == nil {
			userInfo.Email = email
			userInfo.EmailVerified = true
		}
	}

	user, err := h.resolveOIDCUser(r.Context(), middleware.RequestFacts(r.Context()), providerName, userInfo)
	if err != nil {
		switch {
		case errors.Is(err, errOIDCNoAccount):
			Forbidden(w, "no account exists for this address — ask an administrator for an invitation")
		case errors.Is(err, errOIDCUnverifiedEmail):
			Forbidden(w, "the provider does not vouch for this address, so it cannot be matched to an existing account")
		case errors.Is(err, repository.ErrEmailNotAllowed):
			Forbidden(w, "this instance does not accept accounts on that email domain")
		default:
			InternalError(w, "failed to create/update user")
		}
		return
	}

	// Establish the session here rather than handing back a code to
	// exchange: pages authenticate by cookie, so there is nothing for a
	// second round trip to do.
	if err := h.startSession(w, r, user); err != nil {
		InternalError(w, "failed to start session")
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (h *AuthHandler) startSession(w http.ResponseWriter, r *http.Request, user *model.User) error {
	accessToken, refreshToken, expiresAt, err := h.issueTokens(r, user)
	if err != nil {
		return err
	}

	middleware.SetSession(w, h.baseURL, accessToken, refreshToken,
		h.jwtManager.GetAccessExpiry(), time.Until(expiresAt))

	return nil
}

var (
	errOIDCNoAccount       = errors.New("no local account for this identity")
	errOIDCUnverifiedEmail = errors.New("provider did not verify the email address")
)

// An administrator-provisioned account can be linked on its first OIDC sign-in.
// Creating an account for a new address requires operator-enabled registration.
//
// Joining by address is only safe when the provider says the address is
// verified: without that claim a directory where anyone may type their own
// email is a way to take over a colleague's account.
func (h *AuthHandler) resolveOIDCUser(ctx context.Context, facts model.RequestFacts, providerName string, info *auth.UserInfo) (*model.User, error) {
	subject := info.Subject
	user, err := h.userRepo.GetByOIDC(ctx, &providerName, &subject)
	if err != nil {
		return nil, err
	}
	if user != nil {
		return user, nil
	}

	if info.Email != "" {
		existing, err := h.userRepo.GetByEmail(ctx, info.Email)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			if !info.EmailVerified {
				return nil, errOIDCUnverifiedEmail
			}
			if err := h.userRepo.LinkOIDC(ctx, existing.ID, providerName, subject); err != nil {
				return nil, err
			}
			existing.OIDCProvider = &providerName
			existing.OIDCSubject = &subject
			return existing, nil
		}
	}

	if !h.allowOIDCRegistration {
		return nil, errOIDCNoAccount
	}

	var avatarURL *string
	if info.AvatarURL != "" {
		avatarURL = &info.AvatarURL
	}

	created := &model.User{
		Email:        strings.ToLower(strings.TrimSpace(info.Email)),
		Name:         info.Name,
		AvatarURL:    avatarURL,
		OIDCProvider: &providerName,
		OIDCSubject:  &subject,
	}
	if created.Email == "" {
		return nil, fmt.Errorf("provider returned no email address")
	}
	if created.Name == "" {
		created.Name = created.Email
	}
	if err := h.userRepo.Create(ctx, created); err != nil {
		return nil, err
	}

	h.auditService.Log(facts, service.AuditEntry{
		UserID:       &created.ID,
		ActorLabel:   created.Email,
		Action:       model.AuditUserRegister,
		ResourceType: "user",
		ResourceID:   created.ID,
		Metadata:     model.JSONB{"provider": providerName},
	})

	return created, nil
}

func (h *AuthHandler) getGitHubUserInfo(ctx context.Context, provider *auth.OIDCProvider, token *oauth2.Token) (*auth.UserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token.AccessToken))
	req.Header.Set("Accept", "application/json")

	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github API returned status %d", resp.StatusCode)
	}

	var ghUser struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&ghUser); err != nil {
		return nil, err
	}

	if ghUser.Email == "" {
		ghUser.Email, _ = h.getGitHubPrimaryEmail(ctx, token.AccessToken)
	}

	name := ghUser.Name
	if name == "" {
		name = ghUser.Login
	}

	return &auth.UserInfo{
		Subject: fmt.Sprintf("%d", ghUser.ID),
		Email:   ghUser.Email,
		// Both sources are verified addresses: GitHub only publishes an address
		// on the profile once it is confirmed, and the fallback below filters
		// on the verified flag.
		EmailVerified: ghUser.Email != "",
		Name:          name,
		AvatarURL:     ghUser.AvatarURL,
	}, nil
}

func (h *AuthHandler) getGitHubPrimaryEmail(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user/emails", nil)
	if err != nil {
		return "", err
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", accessToken))
	req.Header.Set("Accept", "application/json")

	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github API returned status %d", resp.StatusCode)
	}

	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&emails); err != nil {
		return "", err
	}

	for _, email := range emails {
		if email.Primary && email.Verified {
			return email.Email, nil
		}
	}

	for _, email := range emails {
		if email.Verified {
			return email.Email, nil
		}
	}

	return "", fmt.Errorf("no verified email found")
}

type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type TokenResponse struct {
	AccessToken  string      `json:"access_token"`
	RefreshToken string      `json:"refresh_token,omitempty"`
	ExpiresIn    int         `json:"expires_in"`
	User         *model.User `json:"user"`
}

func (h *AuthHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	if h.throttled(w, r, "refresh") {
		return
	}

	var req RefreshRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.RefreshToken == "" {
		BadRequest(w, "refresh_token required")
		return
	}

	rotation, err := h.tokenRepo.RotateOrJoin(r.Context(), req.RefreshToken, h.jwtManager.GenerateRefreshToken)
	if err != nil {
		if errors.Is(err, repository.ErrRefreshTokenRotating) {
			w.Header().Set("Retry-After", "1")
			Conflict(w, "refresh already in progress")
			return
		}
		if !errors.Is(err, repository.ErrInvalidRefreshToken) && !errors.Is(err, repository.ErrRefreshTokenReplay) {
			InternalError(w, "failed to rotate refresh token")
			return
		}
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("refresh", "failure").Inc()
		Unauthorized(w, "invalid or expired refresh token")
		return
	}

	user, err := h.userRepo.GetByID(r.Context(), rotation.Stored.UserID)
	if err != nil || user == nil {
		if err == nil {
			h.spendAttempt(r)
			metrics.AuthAttempts.WithLabelValues("refresh", "failure").Inc()
		}
		Unauthorized(w, "user not found")
		return
	}

	accessToken, err := h.jwtManager.GenerateAccessToken(user)
	if err != nil {
		InternalError(w, "failed to generate access token")
		return
	}

	Success(w, TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: rotation.Token,
		ExpiresIn:    int(h.jwtManager.GetAccessExpiry().Seconds()),
		User:         user,
	})
}

func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	var req RefreshRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.RefreshToken == "" {
		BadRequest(w, "refresh_token required")
		return
	}

	// Revoke the refresh token. A token that is already gone (expired, or
	// revoked by an earlier logout) is success here, and a database failure is
	// not worth failing the logout over, but it is worth a trace.
	if err := h.tokenRepo.Revoke(r.Context(), req.RefreshToken); err != nil {
		slog.Warn("logout: refresh token revocation failed",
			"error", err)
	}

	NoContent(w)
}

func generateRandomStateE() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(cryptoRand.Reader, b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}
