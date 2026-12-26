package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
)

type projectMutation struct {
	q            *sqlc.Queries
	projectID    uuid.UUID
	quota        int64
	versionLimit int
	// trashed holds the events of entries this change replaced or used up.
	trashed []sqlc.CreateFileEventParams
}

// LockProjectMutation takes the project's tree lock for the life of tx.
func LockProjectMutation(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) error {
	const namespace = 4271
	if err := sqlc.New(tx).LockProjectMutation(ctx, sqlc.LockProjectMutationParams{LockNamespace: namespace, ProjectKey: projectID.String()}); err != nil {
		return fmt.Errorf("locking project tree: %w", err)
	}
	return nil
}

// mutateProject acquires the advisory lock, then the quota row lock when
// needed, before any operation can lock entry rows.
func mutateProject[T any](ctx context.Context, db *DB, projectID uuid.UUID, lockQuota bool, fn func(*projectMutation) (T, error)) (T, error) {
	var zero T
	tx, q, err := db.BeginTx(ctx)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := LockProjectMutation(ctx, tx, projectID); err != nil {
		return zero, err
	}
	m := &projectMutation{q: q, projectID: projectID}
	if lockQuota {
		if _, err := q.LockProjectStorageBackend(ctx, projectID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return zero, ErrProjectNotFound
			}
			return zero, fmt.Errorf("locking project quota: %w", err)
		}
		limits, err := q.ProjectQuota(ctx, projectID)
		if err != nil {
			return zero, fmt.Errorf("reading project quota: %w", err)
		}
		m.quota, m.versionLimit = limits.StorageQuotaBytes, int(limits.FileVersionLimit)
	}
	result, err := fn(m)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("committing project mutation: %w", err)
	}
	return result, nil
}

func (db *DB) mutateProject(ctx context.Context, projectID uuid.UUID, lockQuota bool, fn func(*projectMutation) error) error {
	_, err := mutateProject(ctx, db, projectID, lockQuota, func(m *projectMutation) (struct{}, error) {
		return struct{}{}, fn(m)
	})
	return err
}

func (m *projectMutation) lockFile(ctx context.Context, id uuid.UUID, notFound error) (sqlc.File, error) {
	row, err := m.q.GetFileForMutationForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, notFound
	}
	if err != nil {
		return row, fmt.Errorf("locking file: %w", err)
	}
	return row, nil
}

func (m *projectMutation) lockFileInProject(ctx context.Context, id uuid.UUID, check authorization.FileMutationCheck, notFound error) (*FileWithPath, error) {
	row, err := m.lockFile(ctx, id, notFound)
	if err != nil {
		return nil, err
	}
	parent, err := m.lockFolder(ctx, row.FolderID, notFound)
	if err != nil {
		return nil, err
	}
	if err := m.checkFile(ctx, row, parent.Path, check); err != nil {
		return nil, err
	}
	file, err := fileToModel(row)
	if err != nil {
		return nil, err
	}
	return &FileWithPath{File: file, FolderPath: parent.Path}, nil
}

func (m *projectMutation) checkFile(ctx context.Context, row sqlc.File, folderPath string, check authorization.FileMutationCheck) error {
	snapshot := authorization.FileSnapshot{ID: row.ID, ProjectID: m.projectID, FolderID: row.FolderID, FolderPath: folderPath, Name: row.Name, RevisionID: row.RevisionID}
	return check(ctx, snapshot, &txAccess{queries: m.q})
}

func (m *projectMutation) lockFolder(ctx context.Context, id uuid.UUID, notFound error) (sqlc.Folder, error) {
	row, err := m.q.GetFolderForMutationForUpdate(ctx, sqlc.GetFolderForMutationForUpdateParams{ID: id, ProjectID: m.projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, notFound
	}
	if err != nil {
		return row, fmt.Errorf("locking folder: %w", err)
	}
	return row, nil
}

func (m *projectMutation) lockMutableFolder(ctx context.Context, folderID uuid.UUID, missing error) (sqlc.Folder, error) {
	folder, err := m.lockFolder(ctx, folderID, missing)
	if err != nil {
		return folder, err
	}
	return folder, CheckMutableFolder(folder.Path)
}

func (m *projectMutation) checkFolder(ctx context.Context, row sqlc.Folder, check authorization.FolderMutationCheck) error {
	snapshot := authorization.FolderSnapshot{ID: row.ID, ProjectID: m.projectID, ParentID: NullableToUUIDPtr(row.ParentID), Path: row.Path}
	return check(ctx, snapshot, &txAccess{queries: m.q})
}
