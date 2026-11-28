package web

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/repository"
)

// roleOptions returns the role definitions the current UI can assign.
// If the catalogue cannot be read, the selectors offer built-in roles.
func (s *Server) roleOptions(ctx context.Context, scope string) []repository.RoleDefinition {
	roles, err := s.deps.AuthorizationRepo.ListRoles(ctx, scope)
	if err == nil {
		return roles
	}
	s.deps.Logger.Warn("failed to list roles for selector", "scope", scope, "error", err)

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

func roleValue(role repository.RoleDefinition) string {
	if role.ID == uuid.Nil {
		return "role:" + role.Slug
	}
	return role.ID.String()
}

func defaultRole(roles []repository.RoleDefinition, slug string) string {
	for _, role := range roles {
		if role.Slug == slug {
			return roleValue(role)
		}
	}
	if len(roles) > 0 {
		return roleValue(roles[0])
	}
	return "role:viewer"
}

type roleRow struct {
	repository.RoleDefinition
	Details []permissionOption
}

func roleRows(roles []repository.RoleDefinition, options []permissionOption) []roleRow {
	catalog := make(map[authorization.Action]permissionOption, len(options))
	for _, option := range options {
		catalog[option.Slug] = option
	}
	rows := make([]roleRow, 0, len(roles))
	for _, role := range roles {
		row := roleRow{RoleDefinition: role}
		for _, slug := range role.Permissions {
			permission, ok := catalog[authorization.Action(slug)]
			if !ok {
				permission = permissionOption{Slug: authorization.Action(slug), DisplayName: slug, Description: "Permission definition unavailable."}
			}
			row.Details = append(row.Details, permission)
		}
		rows = append(rows, row)
	}
	return rows
}
