package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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
	Role model.Role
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
	query := `
		SELECT p.id, p.name, p.slug, p.description, p.owner_id, p.storage_backend,
		       p.storage_quota_bytes, p.owner_group_id, p.created_by_user_id,
		       p.created_at, p.updated_at,
		       p.owner_group_id = $1 AS owned, tpa.role
		FROM projects p
		LEFT JOIN team_project_access tpa ON tpa.project_id = p.id AND tpa.group_id = $1
		WHERE p.owner_group_id = $1 OR tpa.group_id = $1
		ORDER BY p.name`

	rows, err := r.db.Pool.Query(ctx, query, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to list projects for group: %w", err)
	}
	defer rows.Close()

	out := make([]TeamProject, 0)
	for rows.Next() {
		var (
			item  TeamProject
			owned *bool
			role  *model.Role
		)
		if err := rows.Scan(
			&item.Project.ID, &item.Project.Name, &item.Project.Slug, &item.Project.Description,
			&item.Project.OwnerID, &item.Project.StorageBackend, &item.Project.StorageQuotaBytes,
			&item.Project.OwnerGroupID, &item.Project.CreatedByUserID,
			&item.Project.CreatedAt, &item.Project.UpdatedAt,
			&owned, &role,
		); err != nil {
			return nil, fmt.Errorf("failed to scan team project: %w", err)
		}
		item.Owned = owned != nil && *owned
		if role != nil {
			item.Role = *role
		}
		out = append(out, item)
	}

	return out, rows.Err()
}

// GrantAccess gives a team a role over a project, replacing any role it already
// had there.
func (r *TeamRepository) GrantAccess(ctx context.Context, groupID, projectID uuid.UUID, role model.Role) error {
	_, err := r.db.Pool.Exec(ctx, `
		INSERT INTO team_project_access (group_id, project_id, role)
		VALUES ($1, $2, $3)
		ON CONFLICT (group_id, project_id) DO UPDATE SET role = EXCLUDED.role`,
		groupID, projectID, role,
	)
	if err != nil {
		return fmt.Errorf("failed to grant team access: %w", err)
	}
	return nil
}

// RevokeAccess removes a team's access to a project. Ownership is untouched.
func (r *TeamRepository) RevokeAccess(ctx context.Context, groupID, projectID uuid.UUID) error {
	_, err := r.db.Pool.Exec(ctx,
		`DELETE FROM team_project_access WHERE group_id = $1 AND project_id = $2`,
		groupID, projectID,
	)
	if err != nil {
		return fmt.Errorf("failed to revoke team access: %w", err)
	}
	return nil
}

// SetOwnerGroup makes a team the owner of a project, or clears the owner when
// groupID is nil.
func (r *TeamRepository) SetOwnerGroup(ctx context.Context, projectID uuid.UUID, groupID *uuid.UUID) error {
	tag, err := r.db.Pool.Exec(ctx,
		`UPDATE projects SET owner_group_id = $2, updated_at = NOW() WHERE id = $1`,
		projectID, groupID,
	)
	if err != nil {
		return fmt.Errorf("failed to set owning team: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("project not found")
	}
	return nil
}

// isForeignKeyViolation reports whether err is PostgreSQL's 23503.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}
