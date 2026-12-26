package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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

type TeamRole struct {
	ID   uuid.UUID
	Slug string
}

// TeamAccessChange is a team's role in a project before and after a change.
// No role means no access.
type TeamAccessChange struct {
	Group     *model.Group
	ProjectID uuid.UUID
	Old, New  *TeamRole
}

// GrantAccessWithRoleID returns ErrTeamAccessUnchanged when the team already has the role.
func (r *TeamRepository) GrantAccessWithRoleID(ctx context.Context, groupID, projectID, roleID uuid.UUID, audit AuditEvent[TeamAccessChange]) error {
	return r.changeAccess(ctx, groupID, projectID, audit, func(queries *sqlc.Queries, old *TeamRole) error {
		if old != nil && old.ID == roleID {
			return ErrTeamAccessUnchanged
		}
		rows, err := queries.GrantTeamProjectAccessWithRoleID(ctx, sqlc.GrantTeamProjectAccessWithRoleIDParams{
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
	})
}

// RevokeAccess removes a team's access to a project. Ownership is untouched.
// It returns ErrTeamAccessUnchanged when the team has no access.
func (r *TeamRepository) RevokeAccess(ctx context.Context, groupID, projectID uuid.UUID, audit AuditEvent[TeamAccessChange]) error {
	return r.changeAccess(ctx, groupID, projectID, audit, func(queries *sqlc.Queries, old *TeamRole) error {
		if old == nil {
			return ErrTeamAccessUnchanged
		}
		if err := queries.RevokeTeamProjectAccess(ctx, sqlc.RevokeTeamProjectAccessParams{GroupID: groupID, ProjectID: projectID}); err != nil {
			return fmt.Errorf("failed to revoke team access: %w", err)
		}
		return nil
	})
}

// changeAccess locks the group, so the old role in the event is the one that
// the change replaced.
func (r *TeamRepository) changeAccess(ctx context.Context, groupID, projectID uuid.UUID, audit AuditEvent[TeamAccessChange], change func(*sqlc.Queries, *TeamRole) error) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (TeamAccessChange, error) {
		group, err := lockGroup(ctx, queries, groupID)
		if err != nil {
			return TeamAccessChange{}, err
		}
		old, err := teamProjectRole(ctx, queries, groupID, projectID)
		if err != nil {
			return TeamAccessChange{}, err
		}
		if err := change(queries, old); err != nil {
			return TeamAccessChange{}, err
		}
		current, err := teamProjectRole(ctx, queries, groupID, projectID)
		if err != nil {
			return TeamAccessChange{}, err
		}
		return TeamAccessChange{Group: group, ProjectID: projectID, Old: old, New: current}, nil
	})
	return err
}

// teamProjectRole returns nil when the team has no access to the project.
func teamProjectRole(ctx context.Context, queries *sqlc.Queries, groupID, projectID uuid.UUID) (*TeamRole, error) {
	row, err := queries.GetTeamProjectRole(ctx, sqlc.GetTeamProjectRoleParams{GroupID: groupID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get team role: %w", err)
	}
	role := TeamRole(row)
	return &role, nil
}
