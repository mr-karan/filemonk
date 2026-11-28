// Package middleware provides HTTP middleware for FileMonk.
package middleware

import (
	"context"

	"github.com/mr-karan/filemonk/internal/model"
)

// contextKey is an unexported type for context keys in this package,
// preventing collisions with keys defined in other packages.
type contextKey string

const (
	// userContextKey is the context key for the authenticated *model.User.
	userContextKey contextKey = "user"

	// projectContextKey is the context key for the current *model.Project.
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

// WithUser returns a new context with the given user attached.
func WithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

// WithProject returns a new context with the given project attached.
func WithProject(ctx context.Context, project *model.Project) context.Context {
	return context.WithValue(ctx, projectContextKey, project)
}
