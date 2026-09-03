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

// MemberRepository provides database operations for project membership.
type MemberRepository struct {
	db *DB
}

// NewMemberRepository creates a new MemberRepository.
func NewMemberRepository(db *DB) *MemberRepository {
	return &MemberRepository{db: db}
}

// GetUserRole returns the role a user holds over a whole project: the stronger
// of their own membership row and the access their teams have.
// The second return value is false when neither reaches the project.
//
// Share grants are deliberately absent, and must stay absent. A grant is scoped
// to one file or folder, so counting it here would turn a grant on a single
// folder into that role across the entire project — every other folder, the
// member list, the audit log. The resource-level role, which is what a grant
// actually confers, is resolved separately in internal/handler/shared.go as
// max(project role, grants matching that exact path).
func (r *MemberRepository) GetUserRole(ctx context.Context, projectID, userID uuid.UUID) (model.Role, bool, error) {
	// The candidates are gathered first and ranked afterwards so the two
	// sources are compared on one scale — a direct viewer plus a team editor is
	// an editor, whichever order the rows come back in.
	query := `
		SELECT role FROM (
			SELECT pm.role FROM project_members pm
			WHERE pm.project_id = $1 AND pm.user_id = $2
			UNION ALL
			SELECT tpa.role FROM team_project_access tpa
			JOIN group_members gm ON gm.group_id = tpa.group_id
			WHERE tpa.project_id = $1 AND gm.user_id = $2
		) AS roles
		ORDER BY ` + roleRankSQL + ` DESC
		LIMIT 1`

	var role model.Role
	err := r.db.Pool.QueryRow(ctx, query, projectID, userID).Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to get user role in project: %w", err)
	}
	return role, true, nil
}

func (r *MemberRepository) ListByProject(ctx context.Context, projectID uuid.UUID) ([]*model.ProjectMemberWithUser, error) {
	rows, err := r.db.Queries.ListProjectMembers(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list project members: %w", err)
	}
	out := make([]*model.ProjectMemberWithUser, 0, len(rows))
	for _, row := range rows {
		out = append(out, &model.ProjectMemberWithUser{ProjectMember: model.ProjectMember{ProjectID: row.ProjectID, UserID: row.UserID, Role: model.Role(row.Role), CreatedAt: row.CreatedAt.Time}, User: &model.User{ID: row.UserID, Email: row.Email, Name: row.UserName, AvatarURL: row.AvatarUrl, IsAdmin: row.IsAdmin}})
	}
	return out, nil
}

func (r *MemberRepository) Get(ctx context.Context, projectID, userID uuid.UUID) (*model.ProjectMember, error) {
	row, err := r.db.Queries.GetProjectMember(ctx, sqlc.GetProjectMemberParams{ProjectID: projectID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get project member: %w", err)
	}
	return &model.ProjectMember{ProjectID: row.ProjectID, UserID: row.UserID, Role: model.Role(row.Role), CreatedAt: row.CreatedAt.Time}, nil
}

func (r *MemberRepository) Add(ctx context.Context, member *model.ProjectMember) error {
	_, err := r.db.Queries.AddProjectMember(ctx, sqlc.AddProjectMemberParams{ProjectID: member.ProjectID, UserID: member.UserID, Role: sqlc.UserRole(member.Role)})
	return err
}

func (r *MemberRepository) UpdateRole(ctx context.Context, projectID, userID uuid.UUID, role model.Role) error {
	_, err := r.db.Queries.UpdateProjectMemberRole(ctx, sqlc.UpdateProjectMemberRoleParams{ProjectID: projectID, UserID: userID, Role: sqlc.UserRole(role)})
	return err
}

func (r *MemberRepository) Remove(ctx context.Context, projectID, userID uuid.UUID) error {
	return r.db.Queries.RemoveProjectMember(ctx, sqlc.RemoveProjectMemberParams{ProjectID: projectID, UserID: userID})
}
