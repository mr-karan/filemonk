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
	return memberToModel(row), nil
}

func memberToModel(row sqlc.GetProjectMemberRow) *model.ProjectMember {
	return &model.ProjectMember{ProjectID: row.ProjectID, UserID: row.UserID, RoleID: row.RoleID, Role: model.Role(row.RoleSlug), RoleName: row.RoleName, CreatedAt: row.CreatedAt.Time}
}

// PreviousMember is a member as they were before a change.
type PreviousMember struct {
	*model.ProjectMember
	Name, Email string
}

// lockMember keeps the member's role as it is until the transaction ends.
func lockMember(ctx context.Context, queries *sqlc.Queries, projectID, userID uuid.UUID) (PreviousMember, error) {
	if _, err := queries.LockProjectMember(ctx, sqlc.LockProjectMemberParams{ProjectID: projectID, UserID: userID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PreviousMember{}, ErrMemberNotFound
		}
		return PreviousMember{}, fmt.Errorf("failed to lock project member: %w", err)
	}
	row, err := queries.GetProjectMember(ctx, sqlc.GetProjectMemberParams{ProjectID: projectID, UserID: userID})
	if err != nil {
		return PreviousMember{}, fmt.Errorf("failed to read the locked project member: %w", err)
	}
	return PreviousMember{ProjectMember: memberToModel(row), Name: row.UserName, Email: row.Email}, nil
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

// UpdateRoleID returns ErrMemberNotFound if the user is not a member.
func (r *MemberRepository) UpdateRoleID(ctx context.Context, projectID, userID, roleID uuid.UUID, audit AuditEvent[PreviousMember]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (PreviousMember, error) {
		previous, err := lockMember(ctx, queries, projectID, userID)
		if err != nil {
			return PreviousMember{}, err
		}
		if _, err := queries.UpdateProjectMemberRoleID(ctx, sqlc.UpdateProjectMemberRoleIDParams{
			ProjectID: projectID,
			UserID:    userID,
			RoleID:    roleID,
		}); err != nil {
			return PreviousMember{}, fmt.Errorf("failed to update project member role: %w", err)
		}
		return previous, nil
	})
	return err
}

// Remove returns ErrMemberNotFound if the user is not a member.
func (r *MemberRepository) Remove(ctx context.Context, projectID, userID uuid.UUID, audit AuditEvent[PreviousMember]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (PreviousMember, error) {
		previous, err := lockMember(ctx, queries, projectID, userID)
		if err != nil {
			return PreviousMember{}, err
		}
		if err := queries.RemoveProjectMember(ctx, sqlc.RemoveProjectMemberParams{ProjectID: projectID, UserID: userID}); err != nil {
			return PreviousMember{}, fmt.Errorf("failed to remove project member: %w", err)
		}
		return previous, nil
	})
	return err
}
