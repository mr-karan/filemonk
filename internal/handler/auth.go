package handler

import (
	"context"
	cryptoRand "crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

type AuthHandler struct {
	oidcManager  *auth.OIDCManager
	oidcLogin    service.OIDCLogin
	jwtManager   *auth.JWTManager
	userRepo     *repository.UserRepository
	tokenRepo    *repository.TokenRepository
	auditService *service.AuditService
	baseURLs     httpx.BaseURLs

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
	oidcLogin service.OIDCLogin,
	jwtManager *auth.JWTManager,
	userRepo *repository.UserRepository,
	tokenRepo *repository.TokenRepository,
	auditService *service.AuditService,
	baseURLs httpx.BaseURLs,
	// The HTML form and JSON endpoint share the same password login service.
	passwordLogin service.PasswordLogin,
	resetAttempts *ratelimit.Limiter,
	resetCooldown *ratelimit.Limiter,
	mailService *service.MailService,
	logger *slog.Logger,
) *AuthHandler {
	ctx, cancel := context.WithCancel(context.Background())
	h := &AuthHandler{
		passwordLogin: passwordLogin,
		resetAttempts: resetAttempts,
		resetCooldown: resetCooldown,
		resetRequests: make(chan passwordResetJob, resetQueueDepth),
		cancelResets:  cancel,
		resetsDone:    make(chan struct{}),
		mail:          mailService,
		logger:        logger.With("component", "auth_handler"),
		oidcManager:   oidcManager,
		oidcLogin:     oidcLogin,
		jwtManager:    jwtManager,
		userRepo:      userRepo,
		tokenRepo:     tokenRepo,
		auditService:  auditService,
		baseURLs:      baseURLs,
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
	if h.passwordLogin.Attempts != nil {
		h.passwordLogin.Attempts.Record(middleware.ClientIPFromContext(r.Context()))
	}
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
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	LoginURL    string `json:"login_url"`
}

func (h *AuthHandler) ListProviders(w http.ResponseWriter, r *http.Request) {
	if h.oidcManager == nil {
		List(w, []ProviderInfo{}, nil)
		return
	}

	providers := h.oidcManager.Providers()
	result := make([]ProviderInfo, 0, len(providers))

	for _, p := range providers {
		result = append(result, ProviderInfo{
			Name:        p.Name,
			DisplayName: p.DisplayName,
			LoginURL:    h.oidcManager.LoginURL(h.baseURLs.For(r), p.Name),
		})
	}

	List(w, result, nil)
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

	session, err := h.passwordLogin.SignIn(r.Context(), middleware.RequestFacts(r.Context()), req.Email, req.Password)
	switch {
	case errors.Is(err, service.ErrPasswordLoginDisabled):
		Forbidden(w, err.Error())
		return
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
	if !h.passwordLogin.IsEnabled() {
		Forbidden(w, service.ErrPasswordLoginDisabled.Error())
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

	facts := middleware.RequestFacts(r.Context())
	user, purpose, err := h.userRepo.RedeemInvite(r.Context(), req.Token, string(hash), func(redeemed repository.InviteRedemption) *model.AuditLog {
		// The invitee is the audit actor on this unauthenticated route. Keep
		// onboarding and password recovery distinct so administrators can
		// investigate a reported lost or stolen link.
		action := model.AuditUserInviteRedeem
		if redeemed.Purpose == repository.PurposePasswordReset {
			action = model.AuditUserPasswordResetCompleted
		}
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID:       &redeemed.User.ID,
			ActorLabel:   redeemed.User.Email,
			Action:       action,
			ResourceType: "user",
			ResourceID:   redeemed.User.ID,
		})
	}, func(ended repository.ResetDisconnect) *model.AuditLog {
		metadata := ended.App.AuditMetadata(ended.User.Name)
		metadata["reason"] = "The password was reset"
		return service.NewAuditLog(facts, service.AuditEntry{
			UserID: &ended.User.ID, ActorLabel: ended.User.Email, Action: model.AuditAppDisconnect,
			ResourceType: "app", ResourceID: ended.App.ID, Metadata: metadata,
		})
	})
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

	metrics.AuthAttempts.WithLabelValues("invite", "success").Inc()

	if purpose == repository.PurposePasswordReset {
		h.mail.SendPasswordChanged(user.ID)
	}

	accessToken, refreshToken, expiresAt, err := h.issueTokens(r, user)
	if err != nil {
		InternalError(w, "invitation redeemed but sign-in failed, please log in")
		return
	}

	// The response remains useful to API clients, while the cookies complete
	// the browser flow the page promised: setting a password signs the person
	// in instead of sending them to type that new password a second time.
	middleware.SetSession(w, h.baseURLs.Primary(), accessToken, refreshToken,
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

type oidcFlow struct {
	Provider string `json:"provider"`
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
}

func (h *AuthHandler) oidcFlowCookieName() string {
	if isHTTPS(h.baseURLs.Primary()) {
		return "__Host-fm_oidc"
	}
	return "fm_oidc"
}

func (h *AuthHandler) setOIDCFlowCookie(w http.ResponseWriter, flow oidcFlow) error {
	raw, err := json.Marshal(flow)
	if err != nil {
		return fmt.Errorf("encode OIDC flow cookie: %w", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     h.oidcFlowCookieName(),
		Value:    base64.RawURLEncoding.EncodeToString(raw),
		Path:     "/",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		Secure:   isHTTPS(h.baseURLs.Primary()),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (h *AuthHandler) readOIDCFlowCookie(r *http.Request) (oidcFlow, error) {
	c, err := r.Cookie(h.oidcFlowCookieName())
	if err != nil {
		return oidcFlow{}, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return oidcFlow{}, fmt.Errorf("decode OIDC flow cookie: %w", err)
	}
	var flow oidcFlow
	if err := json.Unmarshal(raw, &flow); err != nil {
		return oidcFlow{}, fmt.Errorf("parse OIDC flow cookie: %w", err)
	}
	return flow, nil
}

func (h *AuthHandler) clearOIDCFlowCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     h.oidcFlowCookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPS(h.baseURLs.Primary()),
		SameSite: http.SameSiteLaxMode,
	})
}

func isHTTPS(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && u.Scheme == "https"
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
	nonce, err := generateRandomStateE()
	if err != nil {
		InternalError(w, "failed to generate nonce")
		return
	}
	verifier := oauth2.GenerateVerifier()

	if err := h.setOIDCFlowCookie(w, oidcFlow{
		Provider: providerName,
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		Next:     httpx.SafeNext(r.URL.Query().Get("next")),
	}); err != nil {
		InternalError(w, "failed to store flow state")
		return
	}

	authURL := provider.AuthCodeURL(h.baseURLs.For(r), state, nonce, verifier)
	http.Redirect(w, r, authURL, http.StatusTemporaryRedirect)
}

func (h *AuthHandler) Callback(w http.ResponseWriter, r *http.Request) {
	providerName := chi.URLParam(r, "provider")

	provider, ok := h.oidcManager.GetProvider(providerName)
	if !ok {
		NotFound(w, "provider not found")
		return
	}

	fail := func(code string) {
		h.clearOIDCFlowCookie(w)
		http.Redirect(w, r, "/login?sso_error="+url.QueryEscape(code), http.StatusSeeOther)
	}

	ip := middleware.ClientIPFromContext(r.Context())
	if h.passwordLogin.Attempts != nil && !h.passwordLogin.Attempts.Permitted(ip) {
		metrics.AuthAttempts.WithLabelValues("oidc", "rate_limited").Inc()
		fail("rate_limited")
		return
	}

	flow, err := h.readOIDCFlowCookie(r)
	state := r.URL.Query().Get("state")
	if err != nil || flow.Provider != providerName || flow.State == "" ||
		subtle.ConstantTimeCompare([]byte(state), []byte(flow.State)) != 1 {
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		h.logger.WarnContext(r.Context(), "OIDC callback flow cookie or state mismatch", "provider", providerName)
		fail("failed")
		return
	}

	h.clearOIDCFlowCookie(w)

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		h.logger.WarnContext(r.Context(), "OIDC provider returned error", "provider", providerName, "error_code", errParam)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		if errParam == "access_denied" {
			fail("cancelled")
			return
		}
		fail("failed")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		fail("failed")
		return
	}

	token, err := provider.Exchange(r.Context(), h.baseURLs.For(r), code, flow.Verifier)
	if err != nil {
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		// The token endpoint's error_description and body are IdP-supplied
		// text. Log only the code and status.
		attrs := []any{"provider", providerName}
		var retrieveErr *oauth2.RetrieveError
		if errors.As(err, &retrieveErr) {
			status := 0
			if retrieveErr.Response != nil {
				status = retrieveErr.Response.StatusCode
			}
			attrs = append(attrs, "error_code", retrieveErr.ErrorCode, "status", status)
		} else {
			attrs = append(attrs, "error", err)
		}
		h.logger.WarnContext(r.Context(), "OIDC code exchange failed", attrs...)
		fail("failed")
		return
	}

	identity, err := provider.Identity(r.Context(), token, flow.Nonce)
	if err != nil {
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		h.logger.WarnContext(r.Context(), "OIDC identity verification failed", "provider", providerName, "error", err)
		fail("failed")
		return
	}

	facts := middleware.RequestFacts(r.Context())
	user, err := h.oidcLogin.Resolve(r.Context(), facts, providerName, *identity)
	if err != nil {
		var denied *service.OIDCDeniedError
		if errors.As(err, &denied) {
			// Somebody waiting for approval retries because they are waiting.
			// Behind a shared address that would lock out their colleagues.
			if denied.Reason != service.OIDCDenyPendingApproval {
				h.spendAttempt(r)
			}
			metrics.AuthAttempts.WithLabelValues("oidc", "denied").Inc()
			fail(ssoErrorCode(denied.Reason))
			return
		}
		h.logger.ErrorContext(r.Context(), "OIDC user resolution failed", "provider", providerName, "error", err)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		fail("failed")
		return
	}

	// Establish the session here rather than handing back a code to
	// exchange: pages authenticate by cookie, so there is nothing for a
	// second round trip to do.
	if err := h.startSession(w, r, user); err != nil {
		h.logger.ErrorContext(r.Context(), "failed to start OIDC session", "provider", providerName, "error", err)
		metrics.AuthAttempts.WithLabelValues("oidc", "failure").Inc()
		fail("failed")
		return
	}

	loginMeta := model.JSONB{
		"provider": providerName,
		"issuer":   identity.Issuer,
	}
	if claimed := strings.ToLower(strings.TrimSpace(identity.Email)); claimed != "" && !strings.EqualFold(claimed, user.Email) {
		loginMeta["email_claim"] = claimed
	}
	if h.auditService != nil {
		h.auditService.Log(facts, service.AuditEntry{
			UserID:       &user.ID,
			ActorLabel:   user.Email,
			Action:       model.AuditUserOIDCLogin,
			ResourceType: "user",
			ResourceID:   user.ID,
			Metadata:     loginMeta,
		})
	}

	metrics.AuthAttempts.WithLabelValues("oidc", "success").Inc()
	http.Redirect(w, r, httpx.SafeNext(flow.Next), http.StatusSeeOther)
}

func ssoErrorCode(reason service.OIDCDenial) string {
	switch reason {
	case service.OIDCDenyEmailMissing, service.OIDCDenyEmailUnverified:
		return "email_unverified"
	case service.OIDCDenyPendingApproval:
		return "pending_approval"
	case service.OIDCDenyAllowlistRequired, service.OIDCDenyNoAccount, service.OIDCDenyRegistrationDomain:
		return "no_account"
	case service.OIDCDenyDomainNotAllowed:
		return "domain_not_allowed"
	case service.OIDCDenyIdentityConflict:
		return "identity_conflict"
	default:
		return "failed"
	}
}

func (h *AuthHandler) startSession(w http.ResponseWriter, r *http.Request, user *model.User) error {
	accessToken, refreshToken, expiresAt, err := h.issueTokens(r, user)
	if err != nil {
		return err
	}

	middleware.SetSession(w, h.baseURLs.Primary(), accessToken, refreshToken,
		h.jwtManager.GetAccessExpiry(), time.Until(expiresAt))

	return nil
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

	reject := func() {
		h.spendAttempt(r)
		metrics.AuthAttempts.WithLabelValues("refresh", "failure").Inc()
		Unauthorized(w, "invalid or expired refresh token")
	}

	// Load the account before spending the token, so that a failed lookup
	// leaves the client able to retry with it.
	userID, err := h.tokenRepo.RefreshUserID(r.Context(), req.RefreshToken)
	if errors.Is(err, repository.ErrInvalidRefreshToken) {
		reject()
		return
	}
	if err != nil {
		InternalError(w, "failed to load refresh token")
		return
	}
	user, err := h.userRepo.GetByID(r.Context(), userID)
	if err != nil {
		InternalError(w, "failed to load account")
		return
	}
	if user == nil || user.DeactivatedAt != nil {
		reject()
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
		reject()
		return
	}

	user.PasswordVersion = rotation.PasswordVersion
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
	if err := service.SignOut(r.Context(), h.tokenRepo, h.auditService, middleware.RequestFacts(r.Context()), req.RefreshToken); err != nil {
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
	return base64.RawURLEncoding.EncodeToString(b), nil
}
