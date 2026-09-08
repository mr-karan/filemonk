package repository

import (
	"context"
	"errors"
	"fmt"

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

func (r *FileRepository) Update(ctx context.Context, file *model.File) error {
	result, err := r.db.Queries.UpdateFile(ctx, sqlc.UpdateFileParams{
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

func (r *FileRepository) Search(ctx context.Context, projectID uuid.UUID, query string, folderID *uuid.UUID, limit, offset int) ([]*model.File, int, error) {
	searchPattern := "%" + escapeLike(query) + "%"
	if folderID != nil {
		folderPath, err := r.db.Queries.GetFolderPathForFileSearch(ctx, sqlc.GetFolderPathForFileSearchParams{ID: *folderID, ProjectID: projectID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return []*model.File{}, 0, nil
			}
			return nil, 0, fmt.Errorf("failed to get folder search scope: %w", err)
		}
		pathPattern := escapeLike(folderPath) + "/%"
		if folderPath == "/" {
			pathPattern = "/%"
		}

		total, err := r.db.Queries.CountSearchFilesInFolder(ctx, sqlc.CountSearchFilesInFolderParams{ProjectID: projectID, Name: searchPattern, Path: folderPath, Column4: pathPattern})
		if err != nil {
			return nil, 0, fmt.Errorf("failed to count search results: %w", err)
		}
		results, err := r.db.Queries.SearchFilesInFolder(ctx, sqlc.SearchFilesInFolderParams{ProjectID: projectID, Name: searchPattern, Path: folderPath, Column4: pathPattern, Limit: int32(limit), Offset: int32(offset)})
		if err != nil {
			return nil, 0, fmt.Errorf("failed to search files: %w", err)
		}
		return database.FilesToModels(results), int(total), nil
	}
	total, err := r.db.Queries.CountSearchFiles(ctx, sqlc.CountSearchFilesParams{ProjectID: projectID, Name: searchPattern})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count search results: %w", err)
	}
	results, err := r.db.Queries.SearchFiles(ctx, sqlc.SearchFilesParams{ProjectID: projectID, Name: searchPattern, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to search files: %w", err)
	}
	return database.FilesToModels(results), int(total), nil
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
