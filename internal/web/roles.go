package web

import (
	"context"

	"github.com/mr-karan/filemonk/internal/repository"
)

// roleOptions returns the role definitions the current UI can assign.
// If the catalogue cannot be read, the selectors offer built-in roles.
func (s *Server) roleOptions(ctx context.Context, scope string) []repository.RoleDefinition {
	roles, err := s.authorizationRepo.ListRoles(ctx, scope)
	if err == nil {
		return roles
	}
	s.logger.Warn("failed to list roles for selector", "scope", scope, "error", err)

	if scope == "share" {
		return []repository.RoleDefinition{
			{Slug: "viewer", Scope: scope, DisplayName: "Viewer"},
			{Slug: "uploader", Scope: scope, DisplayName: "Uploader"},
			{Slug: "editor", Scope: scope, DisplayName: "Editor"},
		}
	}

	return []repository.RoleDefinition{
		{Slug: "viewer", Scope: scope, DisplayName: "Viewer"},
		{Slug: "editor", Scope: scope, DisplayName: "Editor"},
		{Slug: "admin", Scope: scope, DisplayName: "Admin"},
	}
}
