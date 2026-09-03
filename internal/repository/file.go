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
	query := `
		SELECT f.id, f.folder_id, f.name, f.size_bytes, f.mime_type, f.storage_key, f.checksum_sha256, f.metadata, f.uploaded_by, f.created_at, f.updated_at, f.expires_at
		FROM files f
		JOIN folders fo ON f.folder_id = fo.id
		WHERE f.id = $1 AND fo.project_id = $2
		  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
		  AND (f.expires_at IS NULL OR f.expires_at > NOW())`

	var file model.File
	err := r.db.Pool.QueryRow(ctx, query, id, projectID).Scan(
		&file.ID, &file.FolderID, &file.Name, &file.SizeBytes, &file.MimeType,
		&file.StorageKey, &file.ChecksumSHA256, &file.Metadata, &file.UploadedBy,
		&file.CreatedAt, &file.UpdatedAt, &file.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file for project: %w", err)
	}
	return &file, nil
}

type FileWithProject struct {
	File    *model.File
	Project *model.Project
}

func (r *FileRepository) GetFileWithProject(ctx context.Context, fileID uuid.UUID) (*FileWithProject, error) {
	query := `
		SELECT 
			f.id, f.folder_id, f.name, f.size_bytes, f.mime_type, f.storage_key, f.checksum_sha256, f.metadata, f.uploaded_by, f.created_at, f.updated_at, f.expires_at,
			p.id, p.name, p.slug, p.description, p.owner_id, p.storage_backend, p.storage_quota_bytes, p.created_at, p.updated_at
		FROM files f
		JOIN folders fo ON f.folder_id = fo.id
		JOIN projects p ON fo.project_id = p.id
		WHERE f.id = $1
		  AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
		  AND (f.expires_at IS NULL OR f.expires_at > NOW())`

	var file model.File
	var project model.Project
	err := r.db.Pool.QueryRow(ctx, query, fileID).Scan(
		&file.ID, &file.FolderID, &file.Name, &file.SizeBytes, &file.MimeType,
		&file.StorageKey, &file.ChecksumSHA256, &file.Metadata, &file.UploadedBy,
		&file.CreatedAt, &file.UpdatedAt, &file.ExpiresAt,
		&project.ID, &project.Name, &project.Slug, &project.Description,
		&project.OwnerID, &project.StorageBackend, &project.StorageQuotaBytes,
		&project.CreatedAt, &project.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file with project: %w", err)
	}
	return &FileWithProject{File: &file, Project: &project}, nil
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

	var countQuery string
	var listQuery string
	var args []interface{}

	if folderID != nil {
		var folderPath string
		err := r.db.Pool.QueryRow(ctx, `
			SELECT path
			FROM folders
			WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL`, *folderID, projectID).Scan(&folderPath)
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

		countQuery = `
			SELECT COUNT(f.id)
			FROM files f
			JOIN folders fo ON f.folder_id = fo.id
			WHERE fo.project_id = $1 AND f.name ILIKE $2
			AND (fo.path = $3 OR fo.path LIKE $4 ESCAPE '\')
			AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
			AND (f.expires_at IS NULL OR f.expires_at > NOW())`
		args = []interface{}{projectID, searchPattern, folderPath, pathPattern}

		listQuery = `
			SELECT f.id, f.folder_id, f.name, f.size_bytes, f.mime_type, f.storage_key, f.checksum_sha256, f.metadata, f.expires_at, f.uploaded_by, f.created_at, f.updated_at
			FROM files f
			JOIN folders fo ON f.folder_id = fo.id
			WHERE fo.project_id = $1 AND f.name ILIKE $2
			AND (fo.path = $3 OR fo.path LIKE $4 ESCAPE '\')
			AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
			AND (f.expires_at IS NULL OR f.expires_at > NOW())
			ORDER BY f.name
			LIMIT $5 OFFSET $6`
		args = append(args, limit, offset)
	} else {
		total, err := r.db.Queries.CountSearchFiles(ctx, sqlc.CountSearchFilesParams{
			ProjectID: projectID,
			Name:      searchPattern,
		})
		if err != nil {
			return nil, 0, fmt.Errorf("failed to count search results: %w", err)
		}

		results, err := r.db.Queries.SearchFiles(ctx, sqlc.SearchFilesParams{
			ProjectID: projectID,
			Name:      searchPattern,
			Limit:     int32(limit),
			Offset:    int32(offset),
		})
		if err != nil {
			return nil, 0, fmt.Errorf("failed to search files: %w", err)
		}

		return database.FilesToModels(results), int(total), nil
	}

	var total int
	var err error
	if folderID != nil {
		err = r.db.Pool.QueryRow(ctx, countQuery, args[:4]...).Scan(&total)
	} else {
		err = r.db.Pool.QueryRow(ctx, countQuery, projectID, searchPattern).Scan(&total)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count search results: %w", err)
	}

	rows, err := r.db.Pool.Query(ctx, listQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to search files: %w", err)
	}
	defer rows.Close()

	var files []*model.File
	for rows.Next() {
		var file model.File
		err := rows.Scan(
			&file.ID, &file.FolderID, &file.Name, &file.SizeBytes, &file.MimeType,
			&file.StorageKey, &file.ChecksumSHA256, &file.Metadata, &file.ExpiresAt, &file.UploadedBy,
			&file.CreatedAt, &file.UpdatedAt,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to scan file: %w", err)
		}
		files = append(files, &file)
	}

	return files, total, nil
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
