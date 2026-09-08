package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/search"
)

type ProjectSearchResult struct {
	Files   []*model.File   `json:"files"`
	Folders []*model.Folder `json:"folders"`
	Total   int             `json:"total"`
}

func (r *FileRepository) SearchProject(ctx context.Context, projectID uuid.UUID, filters search.Filters) (*ProjectSearchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result := &ProjectSearchResult{Files: []*model.File{}, Folders: []*model.Folder{}}
	var scope *string
	if filters.FolderID != nil {
		value, err := r.db.Queries.GetFolderPathForFileSearch(ctx, sqlc.GetFolderPathForFileSearchParams{ID: *filters.FolderID, ProjectID: projectID})
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("resolving search folder: %w", err)
		}
		scope = &value
	}
	prefix := ""
	if scope != nil {
		prefix = escapeLike(strings.TrimSuffix(*scope, "/")) + "/%"
	}
	mimePattern := escapeLike(filters.MIME)
	if strings.HasSuffix(filters.MIME, "/*") {
		mimePattern = escapeLike(strings.TrimSuffix(filters.MIME, "*")) + "%"
	}
	rows, err := r.db.Queries.SearchProjectEntries(ctx, sqlc.SearchProjectEntriesParams{
		ProjectID: projectID, Kind: filters.Kind, NamePattern: "%" + escapeLike(filters.Query) + "%",
		ModifiedFrom: database.TimePtrToTimestamptz(filters.ModifiedFrom), ModifiedBefore: database.TimePtrToTimestamptz(filters.ModifiedBefore),
		FolderPath: scope, FolderPattern: prefix, MimePattern: mimePattern, Uploader: database.UUIDToNullable(filters.Uploader),
		MinSize: filters.MinSize, MaxSize: filters.MaxSize, FileOnly: filters.FileOnly(),
		PageLimit: int32(min(filters.Limit, search.MaxOffset+1-filters.Offset)), PageOffset: int32(filters.Offset),
	})
	if err != nil {
		return nil, fmt.Errorf("searching project: %w", err)
	}
	for _, row := range rows {
		result.Total = int(row.Total)
		switch row.Kind {
		case "file":
			var file model.File
			if err := json.Unmarshal(row.Data, &file); err != nil {
				return nil, fmt.Errorf("decoding search file: %w", err)
			}
			result.Files = append(result.Files, &file)
		case "folder":
			var folder model.Folder
			if err := json.Unmarshal(row.Data, &folder); err != nil {
				return nil, fmt.Errorf("decoding search folder: %w", err)
			}
			result.Folders = append(result.Folders, &folder)
		}
	}
	return result, nil
}
