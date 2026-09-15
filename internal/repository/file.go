package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type FileRepository struct {
	db *DB
}

func NewFileRepository(db *DB) *FileRepository {
	return &FileRepository{db: db}
}

// createTx publishes a file row inside a caller's transaction, so the insert
// can be decided together with something else — the project's remaining quota,
// in the one caller that needs it.
func (r *FileRepository) createTx(ctx context.Context, tx pgx.Tx, file *model.File) error {
	return r.create(ctx, r.db.Queries.WithTx(tx), file)
}

func (r *FileRepository) create(ctx context.Context, q *sqlc.Queries, file *model.File) error {
	if file.ID == uuid.Nil {
		file.ID = uuid.New()
	}

	result, err := q.CreateFile(ctx, sqlc.CreateFileParams{
		ID:             file.ID,
		FolderID:       file.FolderID,
		Name:           file.Name,
		SizeBytes:      file.SizeBytes,
		MimeType:       file.MimeType,
		StorageKey:     file.StorageKey,
		ChecksumSha256: file.ChecksumSHA256,
		Metadata:       database.JSONBToBytes(file.Metadata),
		ExpiresAt:      database.TimePtrToTimestamptz(file.ExpiresAt),
		UploadedBy:     file.UploadedBy,
	})
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	file.CreatedAt = database.TimestamptzToTime(result.CreatedAt)
	file.RevisionID = result.RevisionID
	file.RevisionNumber = result.RevisionNumber
	file.ContentCreatedAt = result.ContentCreatedAt
	file.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

func (r *FileRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.File, error) {
	result, err := r.db.Queries.GetFileByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file: %w", err)
	}
	return database.FileToModel(result), nil
}

func (r *FileRepository) GetByIDForProject(ctx context.Context, id uuid.UUID, projectID uuid.UUID) (*model.File, error) {
	result, err := r.db.Queries.GetFileByIDForProject(ctx, sqlc.GetFileByIDForProjectParams{ID: id, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file for project: %w", err)
	}
	return database.FileToModel(result), nil
}

type FileWithProject struct {
	File    *model.File
	Project *model.Project
}

func (r *FileRepository) GetFileWithProject(ctx context.Context, fileID uuid.UUID) (*FileWithProject, error) {
	result, err := r.db.Queries.GetFileWithProject(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file with project: %w", err)
	}
	file := &model.File{ID: result.FileID, FolderID: result.FileFolderID, Name: result.FileName, SizeBytes: result.FileSizeBytes, MimeType: result.FileMimeType, StorageKey: result.FileStorageKey, ChecksumSHA256: result.FileChecksumSha256, Metadata: database.BytesToJSONB(result.FileMetadata), UploadedBy: result.FileUploadedBy, CreatedAt: database.TimestamptzToTime(result.FileCreatedAt), UpdatedAt: database.TimestamptzToTime(result.FileUpdatedAt), ExpiresAt: database.TimestamptzToTimePtr(result.FileExpiresAt)}
	project := &model.Project{ID: result.ProjectID, Name: result.ProjectName, Slug: result.ProjectSlug, Description: result.ProjectDescription, OwnerID: result.ProjectOwnerID, StorageBackend: model.StorageBackend(result.ProjectStorageBackend), StorageQuotaBytes: result.ProjectStorageQuotaBytes, CreatedAt: database.TimestamptzToTime(result.ProjectCreatedAt), UpdatedAt: database.TimestamptzToTime(result.ProjectUpdatedAt)}
	return &FileWithProject{File: file, Project: project}, nil
}

// RenameWithin changes a file's name and nothing else.
//
// Update is the general writer and sets folder_id, metadata and expires_at from
// whatever its caller loaded beforehand, which reverts a concurrent move or
// expiry change. At share scope it does worse: writing back a stale folder_id
// pulls a file that has been moved out of the grant back inside it.
//
// check re-establishes the caller's authority inside the transaction. Both
// locks are held first, the file row and the folder advisory lock, because a
// file leaves a grant's reach either by moving itself or by its folder moving.
func (r *FileRepository) RenameWithin(ctx context.Context, projectID, fileID uuid.UUID, newName string, check FileMutationCheck) (time.Time, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to begin file rename: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := r.db.Queries.WithTx(tx)

	if err := q.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return time.Time{}, fmt.Errorf("failed to lock project for file rename: %w", err)
	}

	folderID, err := q.GetFileForRenameForUpdate(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, fmt.Errorf("file not found")
		}
		return time.Time{}, fmt.Errorf("failed to lock file for rename: %w", err)
	}

	// Scope, re-established after the join-free lock. Without it this would
	// rename a file in another project under this project's lock.
	owner, err := q.GetFolderProject(ctx, folderID)
	if err != nil || owner != projectID {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, fmt.Errorf("failed to resolve file project: %w", err)
		}
		return time.Time{}, fmt.Errorf("file not found")
	}

	if check != nil {
		snapshot := FileSnapshot{ID: fileID, ProjectID: projectID, FolderID: folderID}
		if err := check(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
			return time.Time{}, err
		}
	}

	updatedAt, err := q.RenameFileInPlace(ctx, sqlc.RenameFileInPlaceParams{ID: fileID, Name: newName})
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to rename file: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, fmt.Errorf("failed to commit file rename: %w", err)
	}

	return database.TimestamptzToTime(updatedAt), nil
}

// Update writes a file's name, folder, metadata and expiry.
//
// projectID is here for the advisory lock, not for scoping. Changing folder_id
// moves the file, and the entry-name trigger then locks the destination folder,
// so without taking the folder mutation lock first this deadlocks against a
// trash of that folder, which locks the folder and then reaches its files.
// Taking the lock first puts every entry-placing path in the same order.
func (r *FileRepository) Update(ctx context.Context, projectID uuid.UUID, file *model.File) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin file update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	if err := queries.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for file update: %w", err)
	}

	result, err := queries.UpdateFile(ctx, sqlc.UpdateFileParams{
		ID:        file.ID,
		Name:      file.Name,
		FolderID:  file.FolderID,
		Metadata:  database.JSONBToBytes(file.Metadata),
		ExpiresAt: database.TimePtrToTimestamptz(file.ExpiresAt),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("file not found")
		}
		return fmt.Errorf("failed to update file: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit file update: %w", err)
	}

	file.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	file.ExpiresAt = database.TimestamptzToTimePtr(result.ExpiresAt)
	return nil
}

func (r *FileRepository) ListByFolder(ctx context.Context, folderID uuid.UUID) ([]*model.File, error) {
	results, err := r.db.Queries.ListFilesByFolder(ctx, folderID)
	if err != nil {
		return nil, fmt.Errorf("failed to list files: %w", err)
	}
	return database.FilesToModels(results), nil
}

type FileWithPath struct {
	*model.File
	FolderPath string
}

func (r *FileRepository) ListByFolderPath(ctx context.Context, projectID uuid.UUID, folderPath string) ([]*FileWithPath, error) {
	escapedPath := escapeLike(folderPath)
	pathPattern := escapedPath + "/%"
	if folderPath == "/" {
		pathPattern = "/%"
	}

	results, err := r.db.Queries.ListFilesByFolderPath(ctx, sqlc.ListFilesByFolderPathParams{
		ProjectID: projectID,
		Path:      folderPath,
		Column3:   pathPattern,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list files by path: %w", err)
	}

	files := make([]*FileWithPath, len(results))
	for i, row := range results {
		files[i] = &FileWithPath{
			File: &model.File{
				ID:             row.ID,
				FolderID:       row.FolderID,
				Name:           row.Name,
				SizeBytes:      row.SizeBytes,
				MimeType:       row.MimeType,
				StorageKey:     row.StorageKey,
				ChecksumSHA256: row.ChecksumSha256,
				Metadata:       database.BytesToJSONB(row.Metadata),
				ExpiresAt:      database.TimestamptzToTimePtr(row.ExpiresAt),
				UploadedBy:     row.UploadedBy,
				CreatedAt:      database.TimestamptzToTime(row.CreatedAt),
				UpdatedAt:      database.TimestamptzToTime(row.UpdatedAt),
			},
			FolderPath: row.FolderPath,
		}
	}
	return files, nil
}

func (r *FileRepository) GetByNameInFolder(ctx context.Context, folderID uuid.UUID, name string) (*model.File, error) {
	result, err := r.db.Queries.GetFileByNameInFolder(ctx, sqlc.GetFileByNameInFolderParams{
		FolderID: folderID,
		Name:     name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file by name: %w", err)
	}
	return database.FileToModel(result), nil
}

func (r *FileRepository) GetProjectIDForFile(ctx context.Context, fileID uuid.UUID) (uuid.UUID, error) {
	projectID, err := r.db.Queries.GetProjectIDForFile(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, fmt.Errorf("failed to get project ID: %w", err)
	}
	return projectID, nil
}
