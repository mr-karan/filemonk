package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// ErrGroupOwnsProjects means a group cannot be deleted because projects still
// name it as their owner.
//
// The database refuses this (owner_group_id is ON DELETE RESTRICT); the point
// of a named error is that the refusal reaches the caller as "transfer these
// first" rather than as a constraint name. Ownership is where a project's
// policy and accounting come from, so a deletion that quietly cleared it would
// leave projects nobody is accountable for.
var ErrGroupOwnsProjects = errors.New("group still owns projects")

// TeamProject is a project a team can reach, and how.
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

// TeamRepository handles the relationships between groups and projects.
type TeamRepository struct {
	db *DB
}

// NewTeamRepository creates a new TeamRepository.
func NewTeamRepository(db *DB) *TeamRepository {
	return &TeamRepository{db: db}
}

// ListProjectsForGroup returns every project the group owns or can reach.
//
// Ownership and access are separate rows and a team can hold both, so the two
// are folded into one entry per project rather than listed twice.
func (r *TeamRepository) ListProjectsForGroup(ctx context.Context, groupID uuid.UUID) ([]TeamProject, error) {
	rows, err := r.db.Queries.ListTeamProjects(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to list projects for group: %w", err)
	}

	out := make([]TeamProject, 0, len(rows))
	for _, row := range rows {
		item := TeamProject{
			Project: model.Project{
				ID:                row.ID,
				Name:              row.Name,
				Slug:              row.Slug,
				Description:       row.Description,
				OwnerID:           row.OwnerID,
				StorageBackend:    model.StorageBackend(row.StorageBackend),
				StorageQuotaBytes: row.StorageQuotaBytes,
				OwnerGroupID:      database.NullableToUUIDPtr(row.OwnerGroupID),
				CreatedByUserID:   database.NullableToUUIDPtr(row.CreatedByUserID),
				CreatedAt:         database.TimestamptzToTime(row.CreatedAt),
				UpdatedAt:         database.TimestamptzToTime(row.UpdatedAt),
			},
			Owned: row.Owned,
		}
		if row.RoleSlug != nil {
			item.Role = model.Role(*row.RoleSlug)
			item.RoleID = database.NullableToUUIDPtr(row.RoleID)
			item.RoleName = *row.RoleName
		}
		out = append(out, item)
	}
	return out, nil
}

// GrantAccess gives a team a role over a project, replacing any role it already
// had there.
func (r *TeamRepository) GrantAccess(ctx context.Context, groupID, projectID uuid.UUID, role model.Role) error {
	err := r.db.Queries.GrantTeamProjectAccess(ctx, sqlc.GrantTeamProjectAccessParams{GroupID: groupID, ProjectID: projectID, Role: sqlc.UserRole(role)})
	if err != nil {
		return fmt.Errorf("failed to grant team access: %w", err)
	}
	return nil
}

// GrantAccessWithRoleID gives a team a normalized project role.
func (r *TeamRepository) GrantAccessWithRoleID(ctx context.Context, groupID, projectID, roleID uuid.UUID) error {
	err := r.db.Queries.GrantTeamProjectAccessWithRoleID(ctx, sqlc.GrantTeamProjectAccessWithRoleIDParams{
		GroupID:   groupID,
		ProjectID: projectID,
		RoleID:    roleID,
	})
	if err != nil {
		return fmt.Errorf("failed to grant team access: %w", err)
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

// SetOwnerGroup makes a team the owner of a project, or clears the owner when
// groupID is nil.
func (r *TeamRepository) SetOwnerGroup(ctx context.Context, projectID uuid.UUID, groupID *uuid.UUID) error {
	updated, err := r.db.Queries.SetProjectOwnerGroup(ctx, sqlc.SetProjectOwnerGroupParams{ID: projectID, OwnerGroupID: database.UUIDToNullable(groupID)})
	if err != nil {
		return fmt.Errorf("failed to set owning team: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("project not found")
	}
	return nil
}

// isForeignKeyViolation reports whether err is PostgreSQL's 23503.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}
