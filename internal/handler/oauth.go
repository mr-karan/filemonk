package handler

import (
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/oauth"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// OAuthHandler answers the apps themselves. People approve them on a page that
// the web package serves.
type OAuthHandler struct {
	apps     *repository.ConnectedAppRepository
	baseURLs httpx.BaseURLs
	renewals *ratelimit.Limiter
	logger   *slog.Logger
}

func NewOAuthHandler(apps *repository.ConnectedAppRepository, baseURLs httpx.BaseURLs, logger *slog.Logger) *OAuthHandler {
	return &OAuthHandler{
		apps: apps, baseURLs: baseURLs, logger: logger,
		// An app needs one renewal an hour.
		renewals: ratelimit.New(30, time.Hour),
	}
}

func (h *OAuthHandler) RegisterRoutes(r chi.Router) {
	r.Get(middleware.ProtectedResourcePath, h.ProtectedResource)
	r.Get(middleware.ProtectedResourcePath+middleware.MCPPath, h.ProtectedResource)
	r.Get("/.well-known/oauth-authorization-server", h.AuthorizationServer)
	r.Post("/oauth/token", h.Token)
}

func scopes() []string { return []string{oauth.ScopeRead, oauth.ScopeWrite} }

// ProtectedResource follows RFC 9728.
func (h *OAuthHandler) ProtectedResource(w http.ResponseWriter, r *http.Request) {
	base := h.baseURLs.For(r)
	JSON(w, http.StatusOK, map[string]any{
		"resource":                 base + middleware.MCPPath,
		"resource_name":            "FileMonk",
		"authorization_servers":    []string{base},
		"scopes_supported":         scopes(),
		"bearer_methods_supported": []string{"header"},
	})
}

// AuthorizationServer follows RFC 8414.
func (h *OAuthHandler) AuthorizationServer(w http.ResponseWriter, r *http.Request) {
	base := h.baseURLs.For(r)
	JSON(w, http.StatusOK, map[string]any{
		"issuer":                                         base,
		"authorization_endpoint":                         base + "/oauth/authorize",
		"token_endpoint":                                 base + "/oauth/token",
		"scopes_supported":                               scopes(),
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func tokenError(w http.ResponseWriter, status int, code, description string) {
	JSON(w, status, map[string]string{"error": code, "error_description": description})
}

// Token trades a code or a refresh token for new tokens (RFC 6749). An app
// proves itself with its code verifier, because it has no secret.
func (h *OAuthHandler) Token(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Pragma", "no-cache")
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/x-www-form-urlencoded" {
		tokenError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
		return
	}
	if err := r.ParseForm(); err != nil {
		tokenError(w, http.StatusBadRequest, "invalid_request", "the body could not be read")
		return
	}
	form := r.PostForm
	for _, values := range form {
		if len(values) > 1 {
			tokenError(w, http.StatusBadRequest, "invalid_request", "a parameter is repeated")
			return
		}
	}
	if r.Header.Get("Authorization") != "" || form.Get("client_secret") != "" || form.Get("client_assertion") != "" {
		tokenError(w, http.StatusUnauthorized, "invalid_client", "apps use token_endpoint_auth_method none")
		return
	}
	clientID := form.Get("client_id")
	if clientID == "" {
		tokenError(w, http.StatusBadRequest, "invalid_request", "client_id is required")
		return
	}
	resource := h.baseURLs.For(r) + middleware.MCPPath
	if !oauth.ValidResource(form.Get("resource"), resource) {
		tokenError(w, http.StatusBadRequest, "invalid_target", "resource must be "+resource)
		return
	}

	var tokens *repository.AppTokens
	var err error
	switch grant := form.Get("grant_type"); grant {
	case "authorization_code":
		tokens, err = h.apps.Exchange(r.Context(), clientID, form.Get("code"), func(redirectURI, challenge string) bool {
			// OAuth 2.1 dropped redirect_uri here, so an app may leave it out.
			sent := form.Get("redirect_uri")
			return (sent == "" || sent == redirectURI) && oauth.VerifyChallenge(challenge, form.Get("code_verifier"))
		}, h.reused(r))
	case "refresh_token":
		tokens, err = h.apps.Renew(r.Context(), clientID, form.Get("refresh_token"), func(connection uuid.UUID) bool {
			return h.renewals.Allow(connection.String())
		}, h.reused(r))
	default:
		tokenError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
		return
	}
	if errors.Is(err, repository.ErrInvalidGrant) {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "connect the app again")
		return
	}
	if errors.Is(err, repository.ErrRenewedTooOften) {
		w.Header().Set("Retry-After", "600")
		tokenError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many renewals; use the access token until it expires")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "failed to issue app tokens", "error", err)
		tokenError(w, http.StatusInternalServerError, "server_error", "internal server error")
		return
	}
	JSON(w, http.StatusOK, tokenResponse{
		AccessToken: tokens.Access, TokenType: "Bearer", ExpiresIn: int(repository.AppAccessLife / time.Second),
		RefreshToken: tokens.Refresh, Scope: oauth.Scope(tokens.App.ReadOnly),
	})
}

// reused records a connection that ended because a code or refresh token came
// back a second time. Nobody is signed in, so the entry has no actor.
func (h *OAuthHandler) reused(r *http.Request) repository.AuditEvent[*model.ConnectedApp] {
	facts := middleware.RequestFacts(r.Context())
	facts.Via = "system"
	return func(app *model.ConnectedApp) *model.AuditLog {
		metadata := app.AuditMetadata("")
		delete(metadata, "account_name")
		metadata["reason"] = "A used code or refresh token was sent again"
		return service.NewAuditLog(facts, service.AuditEntry{
			Action: model.AuditAppDisconnect, ResourceType: "app", ResourceID: app.ID, Metadata: metadata,
		})
	}
}
