package web

import (
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/repository"
)

func defaultRole(roles []repository.RoleDefinition, slug string) string {
	for _, role := range roles {
		if role.Slug == slug {
			return role.ID.String()
		}
	}
	if len(roles) > 0 {
		return roles[0].ID.String()
	}
	return ""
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
