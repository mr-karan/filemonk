package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

func (r *ProjectRepository) PersonalWorkspace(ctx context.Context, ownerID uuid.UUID, create bool, backend model.StorageBackend, facts model.RequestFacts) (*model.Project, error) {
	row, err := r.db.Queries.GetPersonalWorkspace(ctx, UUIDToNullable(&ownerID))
	if err == nil {
		return availablePersonalWorkspace(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("find personal workspace: %w", err)
	}
	if !create {
		return nil, nil
	}

	tx, q, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := q.LockPersonalWorkspaceLifecycle(ctx, ownerID.String()); err != nil {
		return nil, fmt.Errorf("lock personal workspace lifecycle: %w", err)
	}

	row, err = q.GetPersonalWorkspace(ctx, UUIDToNullable(&ownerID))
	if err == nil {
		return availablePersonalWorkspace(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("find personal workspace under lock: %w", err)
	}

	created, err := q.CreatePersonalWorkspace(ctx, sqlc.CreatePersonalWorkspaceParams{
		ID: NewUUID(), OwnerID: ownerID, StorageBackend: sqlc.StorageBackend(backend),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("create personal workspace: %w", err)
	}
	if _, err := createRootFolder(ctx, q, created.ID, ownerID); err != nil {
		return nil, err
	}
	if err := auditWorkspaceLifecycle(ctx, q, created.ID, model.AuditProjectCreate, facts); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit personal workspace: %w", err)
	}
	return projectToModel(sqlc.Project(created)), nil
}

func availablePersonalWorkspace(row sqlc.Project) *model.Project {
	if row.PersonalRetiredAt.Valid {
		return nil
	}
	return projectToModel(row)
}

type PersonalWorkspaceSummary struct {
	ID          uuid.UUID  `json:"id"`
	OwnerID     uuid.UUID  `json:"owner_id"`
	OwnerName   string     `json:"owner_name"`
	OwnerEmail  string     `json:"owner_email"`
	Frozen      bool       `json:"frozen"`
	RetiredAt   *time.Time `json:"retired_at,omitempty"`
	QuotaBytes  int64      `json:"quota_bytes"`
	FileCount   int64      `json:"file_count"`
	StorageUsed int64      `json:"storage_used"`
}

func (r *ProjectRepository) ListPersonalWorkspaces(ctx context.Context, limit, offset int) ([]PersonalWorkspaceSummary, int, error) {
	total, err := r.db.Queries.CountPersonalWorkspaces(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count personal workspaces: %w", err)
	}
	rows, err := r.db.Queries.ListPersonalWorkspaces(ctx, sqlc.ListPersonalWorkspacesParams{Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("list personal workspaces: %w", err)
	}
	out := make([]PersonalWorkspaceSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, PersonalWorkspaceSummary{
			ID: row.ID, OwnerID: row.OwnerID, OwnerName: row.OwnerName, OwnerEmail: row.OwnerEmail,
			Frozen: row.Frozen, RetiredAt: TimestamptzToTimePtr(row.RetiredAt),
			QuotaBytes: row.QuotaBytes, FileCount: row.FileCount, StorageUsed: row.StorageUsed,
		})
	}
	return out, int(total), nil
}

func (r *ProjectRepository) RetirePersonalWorkspace(ctx context.Context, id uuid.UUID, facts model.RequestFacts) error {
	return r.db.mutateProject(ctx, id, false, func(m *projectMutation) error {
		project, err := m.q.GetProjectByID(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !project.PersonalOwnerID.Valid) {
			return ErrProjectNotFound
		}
		if err != nil {
			return fmt.Errorf("find personal workspace for retirement: %w", err)
		}
		return retirePersonalWorkspace(ctx, m.q, project, facts)
	})
}

func retirePersonalWorkspace(ctx context.Context, q *sqlc.Queries, project sqlc.Project, facts model.RequestFacts) error {
	if project.PersonalRetiredAt.Valid {
		return nil
	}
	stamp, err := q.RetirePersonalWorkspace(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("retire personal workspace: %w", err)
	}
	root, err := q.GetPersonalWorkspaceRoot(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("find personal workspace root: %w", err)
	}
	if _, err := q.TrashFolderSubtree(ctx, sqlc.TrashFolderSubtreeParams{ID: root, DeletedAt: stamp}); err != nil {
		return fmt.Errorf("trash personal workspace folders: %w", err)
	}
	if _, err := q.TrashFolderFiles(ctx, sqlc.TrashFolderFilesParams{ID: root, DeletedAt: stamp}); err != nil {
		return fmt.Errorf("trash personal workspace files: %w", err)
	}
	return auditWorkspaceLifecycle(ctx, q, project.ID, model.AuditProjectDelete, facts)
}

func auditWorkspaceLifecycle(ctx context.Context, q *sqlc.Queries, projectID uuid.UUID, action model.AuditAction, facts model.RequestFacts) error {
	return createAuditBatch(ctx, q, []*model.AuditLog{{
		ProjectID: &projectID, UserID: facts.UserID, Action: string(action), ResourceType: "project",
		ResourceID: &projectID, IPAddress: facts.IPAddress, UserAgent: facts.UserAgent,
	}})
}

// lockOwnedWorkspace is taken before the user row lock. Tree writes already
// hold the project lock when checking user foreign keys.
func lockOwnedWorkspace(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, ownerID uuid.UUID) (sqlc.Project, error) {
	if err := q.LockPersonalWorkspaceLifecycle(ctx, ownerID.String()); err != nil {
		return sqlc.Project{}, fmt.Errorf("lock personal workspace lifecycle: %w", err)
	}
	project, err := q.GetPersonalWorkspace(ctx, UUIDToNullable(&ownerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Project{}, nil
	}
	if err != nil {
		return sqlc.Project{}, fmt.Errorf("find owned personal workspace: %w", err)
	}
	if err := LockProjectMutation(ctx, tx, project.ID); err != nil {
		return sqlc.Project{}, err
	}
	// Retention could have removed the project while we waited for its lock.
	project, err = q.GetProjectByID(ctx, project.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Project{}, nil
	}
	return project, err
}

func canPurgeExpiredWorkspaceEntry(ctx context.Context, q *sqlc.Queries, projectID, entryID uuid.UUID, cutoff time.Time) (bool, error) {
	allowed, err := q.CanPurgeExpiredWorkspaceEntry(ctx, sqlc.CanPurgeExpiredWorkspaceEntryParams{
		ProjectID: projectID, EntryID: entryID, Cutoff: cutoff,
	})
	return allowed != nil && *allowed, err
}
