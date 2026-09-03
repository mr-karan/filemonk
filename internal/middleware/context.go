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
	// UserContextKey is the context key for the authenticated *model.User.
	UserContextKey contextKey = "user"

	// ProjectContextKey is the context key for the current *model.Project.
	ProjectContextKey contextKey = "project"

	// RoleContextKey is the context key for the caller's model.Role in the
	// current project.
	RoleContextKey contextKey = "role"
)

// GetUserFromContext retrieves the authenticated user from the request context.
// Returns nil if no user has been set.
func GetUserFromContext(ctx context.Context) *model.User {
	u, _ := ctx.Value(UserContextKey).(*model.User)
	return u
}

// GetProjectFromContext retrieves the current project from the request context.
// Returns nil if no project has been set.
func GetProjectFromContext(ctx context.Context) *model.Project {
	p, _ := ctx.Value(ProjectContextKey).(*model.Project)
	return p
}

// GetRoleFromContext retrieves the caller's role in the current project.
// Returns an empty Role if none has been set.
func GetRoleFromContext(ctx context.Context) model.Role {
	r, _ := ctx.Value(RoleContextKey).(model.Role)
	return r
}

// WithUser returns a new context with the given user attached.
func WithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, UserContextKey, user)
}

// WithProject returns a new context with the given project attached.
func WithProject(ctx context.Context, project *model.Project) context.Context {
	return context.WithValue(ctx, ProjectContextKey, project)
}

// WithRole returns a new context with the given role attached.
func WithRole(ctx context.Context, role model.Role) context.Context {
	return context.WithValue(ctx, RoleContextKey, role)
}
