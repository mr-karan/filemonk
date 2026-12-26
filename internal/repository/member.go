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

type MemberRepository struct {
	db *DB
}

func NewMemberRepository(db *DB) *MemberRepository {
	return &MemberRepository{db: db}
}

// GetUserRole reports project-wide access. A file or folder grant must never
// confer access to other folders, the member list, or the audit log.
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
		out = append(out, &model.ProjectMemberWithUser{ProjectMember: member, User: modelUser(row.User)})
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

func (r *MemberRepository) AddWithRoleID(ctx context.Context, member *model.ProjectMember, roleID uuid.UUID, audit AuditEvent[*model.ProjectMember]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.ProjectMember, error) {
		row, err := queries.AddProjectMemberWithRoleID(ctx, sqlc.AddProjectMemberWithRoleIDParams{
			ProjectID: member.ProjectID,
			UserID:    member.UserID,
			RoleID:    roleID,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to add project member: %w", err)
		}
		member.RoleID = row.RoleID
		member.CreatedAt = row.CreatedAt.Time
		return member, nil
	})
	return err
}

func (r *MemberRepository) UpdateRoleID(ctx context.Context, projectID, userID, roleID uuid.UUID, audit AuditEvent[uuid.UUID]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (uuid.UUID, error) {
		_, err := queries.UpdateProjectMemberRoleID(ctx, sqlc.UpdateProjectMemberRoleIDParams{
			ProjectID: projectID,
			UserID:    userID,
			RoleID:    roleID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrRoleNotFound
		}
		if err != nil {
			return uuid.Nil, fmt.Errorf("failed to update project member role: %w", err)
		}
		return userID, nil
	})
	return err
}

func (r *MemberRepository) Remove(ctx context.Context, projectID, userID uuid.UUID, audit AuditEvent[uuid.UUID]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (uuid.UUID, error) {
		if err := queries.RemoveProjectMember(ctx, sqlc.RemoveProjectMemberParams{ProjectID: projectID, UserID: userID}); err != nil {
			return uuid.Nil, fmt.Errorf("failed to remove project member: %w", err)
		}
		return userID, nil
	})
	return err
}
