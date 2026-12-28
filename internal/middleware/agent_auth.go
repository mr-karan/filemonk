package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/oauth"
	"github.com/mr-karan/filemonk/internal/repository"
)

// MCPPath is where AI agents connect.
const MCPPath = "/mcp"

// ErrTokenUnusable means a token was revoked, has expired, or lost its owner.
var ErrTokenUnusable = errors.New("access token is no longer usable")

// ProtectedResourcePath tells apps how to sign in to MCPPath (RFC 9728).
const ProtectedResourcePath = "/.well-known/oauth-protected-resource"

// AgentAuth accepts the token of an account or a connected app in the
// Authorization header and nothing else, so a page in a signed-in browser
// cannot act as an agent. It does not refuse read-only tokens: every MCP call
// is a POST, so each tool checks.
func (a *Authenticator) AgentAuth(baseURLs httpx.BaseURLs) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.serveAgent(w, r, baseURLs.For(r), next)
		})
	}
}

func (a *Authenticator) serveAgent(w http.ResponseWriter, r *http.Request, baseURL string, next http.Handler) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	token = strings.TrimSpace(token)
	var user *model.User
	var scope *authenticatedPAT
	var err error
	if strings.HasPrefix(token, repository.AppAccessTokenPrefix) {
		user, scope, err = a.appUser(r.Context(), token)
	} else {
		user, scope, err = a.patUser(r.Context(), token, "")
	}
	if isUnusablePAT(err) {
		challenge := `Bearer realm="FileMonk", resource_metadata="` + baseURL + ProtectedResourcePath + MCPPath +
			`", scope="` + oauth.Scope(false) + `"`
		if token != "" {
			challenge += `, error="invalid_token"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		httpx.Error(w, http.StatusUnauthorized, "a FileMonk access token is required")
		return
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	next.ServeHTTP(w, r.WithContext(withAgent(r.Context(), user, scope)))
}

func (a *Authenticator) appUser(ctx context.Context, token string) (*model.User, *authenticatedPAT, error) {
	app, err := a.apps.GetByAccessToken(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	return a.appOwner(ctx, app)
}

// appOwner returns the account behind a connected app.
func (a *Authenticator) appOwner(ctx context.Context, app *model.ConnectedApp) (*model.User, *authenticatedPAT, error) {
	if app == nil {
		return nil, nil, auth.ErrInvalidToken
	}
	user, err := a.activeUser(ctx, app.UserID)
	if err != nil {
		return nil, nil, err
	}
	if user == nil {
		return nil, nil, auth.ErrInvalidToken
	}
	a.touchLastUsed(ctx, app.ID, a.apps.TouchLastUsed)
	return user, &authenticatedPAT{
		PATScope: model.PATScope{ProjectID: app.ProjectID, ReadOnly: app.ReadOnly}, ID: app.ID, App: app.Name,
	}, nil
}

// ResumeAgent signs in the owner of a token or connected app whose ID came from
// a signed transfer link.
func (a *Authenticator) ResumeAgent(ctx context.Context, id uuid.UUID) (context.Context, error) {
	pat, err := a.patRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var user *model.User
	var scope *authenticatedPAT
	if pat != nil {
		user, scope, err = a.patOwner(ctx, pat, "")
	} else {
		var app *model.ConnectedApp
		if app, err = a.apps.GetByID(ctx, id); err == nil {
			user, scope, err = a.appOwner(ctx, app)
		}
	}
	if isUnusablePAT(err) {
		return nil, ErrTokenUnusable
	}
	if err != nil {
		return nil, err
	}
	return withAgent(ctx, user, scope), nil
}

func isUnusablePAT(err error) bool {
	return errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, errPATRevoked) || errors.Is(err, errPATExpired)
}

// withAgent drops instance administrator rights, which would open every
// project to an agent.
func withAgent(ctx context.Context, user *model.User, scope *authenticatedPAT) context.Context {
	user.IsAdmin = false
	return context.WithValue(WithUser(ctx, user), patScopeKey, scope)
}

// AgentToken returns the ID and limits of the token or app behind AgentAuth or
// ResumeAgent.
func AgentToken(ctx context.Context) (uuid.UUID, model.PATScope) {
	scope := patScope(ctx)
	if scope == nil {
		panic("agent token missing from request context")
	}
	return scope.ID, scope.PATScope
}
