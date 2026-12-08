package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type TeamProject struct {
	Project model.Project
	// Owned distinguishes the team that is accountable for the project from
	// teams merely granted access to it.
	Owned bool
	// Role is the access the team confers on its members. Ownership alone
	// confers none, so this is empty for an owned project with no access row.
	Role     model.Role
	RoleID   *uuid.UUID
	RoleName string
}

type TeamRepository struct {
	db *DB
}

func NewTeamRepository(db *DB) *TeamRepository {
	return &TeamRepository{db: db}
}

// ListProjectsForGroup lists each project once even when the team both owns it and has an access grant.
func (r *TeamRepository) ListProjectsForGroup(ctx context.Context, groupID uuid.UUID) ([]TeamProject, error) {
	rows, err := r.db.Queries.ListTeamProjects(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to list projects for group: %w", err)
	}

	out := make([]TeamProject, 0, len(rows))
	for _, row := range rows {
		item := TeamProject{
			Project: *projectToModel(row.Project),
			Owned:   row.Owned,
		}
		if row.RoleSlug != nil {
			item.Role = model.Role(*row.RoleSlug)
			item.RoleID = NullableToUUIDPtr(row.RoleID)
			item.RoleName = *row.RoleName
		}
		out = append(out, item)
	}
	return out, nil
}

func (r *TeamRepository) GrantAccessWithRoleID(ctx context.Context, groupID, projectID, roleID uuid.UUID) error {
	rows, err := r.db.Queries.GrantTeamProjectAccessWithRoleID(ctx, sqlc.GrantTeamProjectAccessWithRoleIDParams{
		GroupID:   groupID,
		ProjectID: projectID,
		RoleID:    roleID,
	})
	if err != nil {
		return fmt.Errorf("failed to grant team access: %w", err)
	}
	if rows == 0 {
		return ErrProjectNotFound
	}
	return nil
}

// RevokeAccess removes a team's access to a project. Ownership is untouched.
func (r *TeamRepository) RevokeAccess(ctx context.Context, groupID, projectID uuid.UUID) error {
	err := r.db.Queries.RevokeTeamProjectAccess(ctx, sqlc.RevokeTeamProjectAccessParams{GroupID: groupID, ProjectID: projectID})
	if err != nil {
		return fmt.Errorf("failed to revoke team access: %w", err)
	}
	return nil
}
