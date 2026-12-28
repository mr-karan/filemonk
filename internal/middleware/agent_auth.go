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
)

// MCPPath is where AI agents connect.
const MCPPath = "/mcp"

// ErrTokenUnusable means a token was revoked, has expired, or lost its owner.
var ErrTokenUnusable = errors.New("access token is no longer usable")

// AgentAuth accepts an access token in the Authorization header and nothing
// else, so a page in a signed-in browser cannot act as an agent. It does not
// refuse read-only tokens: every MCP call is a POST, so each tool checks.
func (a *Authenticator) AgentAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") {
			token = ""
		}
		user, scope, err := a.patUser(r.Context(), strings.TrimSpace(token), "")
		if isUnusablePAT(err) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="FileMonk"`)
			httpx.Error(w, http.StatusUnauthorized, "a FileMonk access token is required")
			return
		}
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		next.ServeHTTP(w, r.WithContext(withAgent(r.Context(), user, scope)))
	})
}

// ResumeAgent signs in the owner of a token whose ID came from a signed
// transfer link.
func (a *Authenticator) ResumeAgent(ctx context.Context, tokenID uuid.UUID) (context.Context, error) {
	pat, err := a.patRepo.GetByID(ctx, tokenID)
	if err != nil {
		return nil, err
	}
	user, scope, err := a.patOwner(ctx, pat, "")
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

// AgentToken returns the ID and limits of the token behind AgentAuth or
// ResumeAgent.
func AgentToken(ctx context.Context) (uuid.UUID, model.PATScope) {
	scope := patScope(ctx)
	if scope == nil {
		panic("agent token missing from request context")
	}
	return scope.ID, scope.PATScope
}
