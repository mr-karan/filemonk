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
	role, err := r.db.Queries.GetEffectiveProjectRole(ctx, sqlc.GetEffectiveProjectRoleParams{ProjectID: projectID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to get user role in project: %w", err)
	}
	return model.Role(role), true, nil
}

func (r *MemberRepository) ListByProject(ctx context.Context, projectID uuid.UUID) ([]*model.ProjectMemberWithUser, error) {
	rows, err := r.db.Queries.ListProjectMembers(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list project members: %w", err)
	}
	out := make([]*model.ProjectMemberWithUser, 0, len(rows))
	for _, row := range rows {
		member := model.ProjectMember{ProjectID: row.ProjectID, UserID: row.UserID, RoleID: row.RoleID, Role: model.Role(row.RoleSlug), RoleName: row.RoleName, CreatedAt: row.CreatedAt.Time}
		out = append(out, &model.ProjectMemberWithUser{ProjectMember: member, User: &model.User{ID: row.UserID, Email: row.Email, Name: row.UserName, AvatarURL: row.AvatarUrl, IsAdmin: row.IsAdmin}})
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
	return &model.ProjectMember{ProjectID: row.ProjectID, UserID: row.UserID, RoleID: row.RoleID, Role: model.Role(row.RoleSlug), RoleName: row.RoleName, CreatedAt: row.CreatedAt.Time}, nil
}

func (r *MemberRepository) Add(ctx context.Context, member *model.ProjectMember) error {
	_, err := r.db.Queries.AddProjectMember(ctx, sqlc.AddProjectMemberParams{ProjectID: member.ProjectID, UserID: member.UserID, Role: sqlc.UserRole(member.Role)})
	return err
}

// AddWithRoleID creates a membership using a normalized role definition.
func (r *MemberRepository) AddWithRoleID(ctx context.Context, member *model.ProjectMember, roleID uuid.UUID) error {
	row, err := r.db.Queries.AddProjectMemberWithRoleID(ctx, sqlc.AddProjectMemberWithRoleIDParams{
		ProjectID: member.ProjectID,
		UserID:    member.UserID,
		RoleID:    roleID,
	})
	if err != nil {
		return fmt.Errorf("failed to add project member: %w", err)
	}
	member.RoleID = row.RoleID
	member.Role = model.Role(row.Role)
	member.CreatedAt = row.CreatedAt.Time
	return nil
}

func (r *MemberRepository) UpdateRole(ctx context.Context, projectID, userID uuid.UUID, role model.Role) error {
	_, err := r.db.Queries.UpdateProjectMemberRole(ctx, sqlc.UpdateProjectMemberRoleParams{ProjectID: projectID, UserID: userID, Role: sqlc.UserRole(role)})
	return err
}

// UpdateRoleID assigns a normalized role to an existing membership.
func (r *MemberRepository) UpdateRoleID(ctx context.Context, projectID, userID, roleID uuid.UUID) error {
	_, err := r.db.Queries.UpdateProjectMemberRoleID(ctx, sqlc.UpdateProjectMemberRoleIDParams{
		ProjectID: projectID,
		UserID:    userID,
		RoleID:    roleID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRoleNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to update project member role: %w", err)
	}
	return nil
}

func (r *MemberRepository) Remove(ctx context.Context, projectID, userID uuid.UUID) error {
	return r.db.Queries.RemoveProjectMember(ctx, sqlc.RemoveProjectMemberParams{ProjectID: projectID, UserID: userID})
}
