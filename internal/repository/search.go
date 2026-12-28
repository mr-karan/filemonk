package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

const searchTimeout = 5 * time.Second

type SearchQuery struct {
	Query          string
	Kind           model.ResourceType
	MIME           string
	Uploader       *uuid.UUID
	FolderID       *uuid.UUID
	ModifiedFrom   *time.Time
	ModifiedBefore *time.Time
	MinSize        *int64
	MaxSize        *int64
	Limit          int
	Offset         int
}

func (q SearchQuery) FileOnly() bool {
	return q.MIME != "" || q.Uploader != nil || q.MinSize != nil || q.MaxSize != nil
}

type ProjectSearchResult struct {
	Files   []*model.File   `json:"files"`
	Folders []*model.Folder `json:"folders"`
	Total   int             `json:"total"`
}

func (r *TreeStore) SearchProject(ctx context.Context, projectID uuid.UUID, filters SearchQuery) (*ProjectSearchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	// The page and the entity loads describe the same tree even when a
	// file moves or is deleted while search is running.
	tx, err := r.db.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("starting search snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.db.Queries.WithTx(tx)

	result := &ProjectSearchResult{Files: []*model.File{}, Folders: []*model.Folder{}}
	var scope *string
	if filters.FolderID != nil {
		value, err := q.GetFolderPathForFileSearch(ctx, sqlc.GetFolderPathForFileSearchParams{ID: *filters.FolderID, ProjectID: projectID})
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("resolving search folder: %w", err)
		}
		scope = &value
	}
	mimePattern := escapeLike(filters.MIME)
	if strings.HasSuffix(filters.MIME, "/*") {
		mimePattern = escapeLike(strings.TrimSuffix(filters.MIME, "*")) + "%"
	}
	rows, err := q.SearchProjectEntries(ctx, sqlc.SearchProjectEntriesParams{
		ProjectID: projectID, Kind: string(filters.Kind), NamePattern: "%" + escapeLike(filters.Query) + "%",
		ModifiedFrom: TimePtrToTimestamptz(filters.ModifiedFrom), ModifiedBefore: TimePtrToTimestamptz(filters.ModifiedBefore),
		FolderPath: scope, MimePattern: mimePattern, Uploader: UUIDToNullable(filters.Uploader),
		MinSize: filters.MinSize, MaxSize: filters.MaxSize, FileOnly: filters.FileOnly(),
		PageLimit: int32(filters.Limit), PageOffset: int32(filters.Offset),
	})
	if err != nil {
		return nil, fmt.Errorf("searching project: %w", err)
	}
	var fileIDs, folderIDs []uuid.UUID
	for _, row := range rows {
		result.Total = int(row.Total)
		switch model.ResourceType(row.Kind) {
		case model.ResourceTypeFile:
			fileIDs = append(fileIDs, row.ID)
		case model.ResourceTypeFolder:
			folderIDs = append(folderIDs, row.ID)
		}
	}
	if len(fileIDs) > 0 {
		files, err := q.GetSearchFiles(ctx, fileIDs)
		if err != nil {
			return nil, fmt.Errorf("loading search files: %w", err)
		}
		result.Files, err = filesToModels(files)
		if err != nil {
			return nil, err
		}
	}
	if len(folderIDs) > 0 {
		folders, err := q.GetSearchFolders(ctx, folderIDs)
		if err != nil {
			return nil, fmt.Errorf("loading search folders: %w", err)
		}
		result.Folders = foldersToModels(folders)
	}
	return result, nil
}

// GetFolders leaves out folders that are gone.
func (r *TreeStore) GetFolders(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*model.Folder, error) {
	rows, err := r.db.Queries.GetSearchFolders(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to get folders: %w", err)
	}
	folders := make(map[uuid.UUID]*model.Folder, len(rows))
	for _, folder := range foldersToModels(rows) {
		folders[folder.ID] = folder
	}
	return folders, nil
}

type SearchUploader struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func (r *TreeStore) SearchUploaders(ctx context.Context, projectID uuid.UUID) ([]SearchUploader, error) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	rows, err := r.db.Queries.ListSearchUploaders(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing project uploaders: %w", err)
	}
	uploaders := make([]SearchUploader, 0, len(rows))
	for _, row := range rows {
		uploaders = append(uploaders, SearchUploader{ID: row.ID, Name: row.Name})
	}
	return uploaders, nil
}
