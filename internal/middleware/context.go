// Package middleware provides HTTP middleware for FileMonk.
package middleware

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

// contextKey is an unexported type for context keys in this package,
// preventing collisions with keys defined in other packages.
type contextKey string

const (
	userContextKey contextKey = "user"
	patScopeKey    contextKey = "pat-scope"

	projectContextKey contextKey = "project"
)

// GetUserFromContext retrieves the authenticated user from the request context.
// Returns nil if no user has been set.
func GetUserFromContext(ctx context.Context) *model.User {
	u, _ := ctx.Value(userContextKey).(*model.User)
	return u
}

// GetProjectFromContext retrieves the current project from the request context.
// Returns nil if no project has been set.
func GetProjectFromContext(ctx context.Context) *model.Project {
	p, _ := ctx.Value(projectContextKey).(*model.Project)
	return p
}

func WithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

func WithProject(ctx context.Context, project *model.Project) context.Context {
	return context.WithValue(ctx, projectContextKey, project)
}

// User returns the user on a route guarded by authentication middleware.
func User(ctx context.Context) *model.User {
	user := GetUserFromContext(ctx)
	if user == nil {
		panic("authenticated user missing from request context")
	}
	return user
}

// Project returns the project on a route guarded by LoadProject.
func Project(ctx context.Context) *model.Project {
	project := GetProjectFromContext(ctx)
	if project == nil {
		panic("loaded project missing from request context")
	}
	return project
}

// authenticatedPAT is the access token or connected app behind a request.
type authenticatedPAT struct {
	model.PATScope
	ID uuid.UUID
	// App is the name of the connected app, and empty for an access token.
	App string
}

// TokenID returns the ID of the access token behind the request, and false for a
// browser session.
func TokenID(ctx context.Context) (uuid.UUID, bool) {
	token := patScope(ctx)
	if token == nil {
		return uuid.Nil, false
	}
	return token.ID, true
}

func patScope(ctx context.Context) *authenticatedPAT {
	scope, _ := ctx.Value(patScopeKey).(*authenticatedPAT)
	return scope
}
