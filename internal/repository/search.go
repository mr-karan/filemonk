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

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/search"
)

type ProjectSearchResult struct {
	Files   []*model.File   `json:"files"`
	Folders []*model.Folder `json:"folders"`
	Total   int             `json:"total"`
}

// SearchProject uses one ordered result set for files and folders. Values are
// bound parameters; only fixed predicates are assembled into the query.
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
	mimePattern := filters.MIME
	if strings.HasSuffix(mimePattern, "/*") {
		mimePattern = escapeLike(strings.TrimSuffix(mimePattern, "*")) + "%"
	}
	query := projectSearchQuery(filters, scope != nil)
	rows, err := r.db.Pool.Query(ctx, query, projectID, "%"+escapeLike(filters.Query)+"%", filters.ModifiedFrom,
		filters.ModifiedBefore, scope, prefix, mimePattern, filters.Uploader, filters.MinSize, filters.MaxSize, min(filters.Limit, search.MaxOffset+1-filters.Offset), filters.Offset)
	if err != nil {
		return nil, fmt.Errorf("searching project: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind *string
		var data []byte
		if err := rows.Scan(&result.Total, &kind, &data); err != nil {
			return nil, fmt.Errorf("reading search result: %w", err)
		}
		if kind == nil {
			continue
		}
		if *kind == "file" {
			var file model.File
			if err := json.Unmarshal(data, &file); err != nil {
				return nil, fmt.Errorf("decoding search file: %w", err)
			}
			result.Files = append(result.Files, &file)
		} else {
			var folder model.Folder
			if err := json.Unmarshal(data, &folder); err != nil {
				return nil, fmt.Errorf("decoding search folder: %w", err)
			}
			result.Folders = append(result.Folders, &folder)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading search results: %w", err)
	}
	return result, nil
}

func projectSearchQuery(f search.Filters, scoped bool) string {
	fileWhere := []string{"fo.project_id = $1", "f.deleted_at IS NULL", "fo.deleted_at IS NULL", "(f.expires_at IS NULL OR f.expires_at > NOW())"}
	folderWhere := []string{"f.project_id = $1", "f.deleted_at IS NULL", "f.parent_id IS NOT NULL"}
	addBoth := func(predicate string) {
		fileWhere = append(fileWhere, predicate)
		folderWhere = append(folderWhere, predicate)
	}
	if f.Query != "" {
		addBoth(`f.name ILIKE $2 ESCAPE '\'`)
	}
	if f.ModifiedFrom != nil {
		addBoth("f.updated_at >= $3")
	}
	if f.ModifiedBefore != nil {
		addBoth("f.updated_at < $4")
	}
	if scoped {
		fileWhere = append(fileWhere, `(fo.path = $5 OR fo.path LIKE $6 ESCAPE '\')`)
		folderWhere = append(folderWhere, `(f.path = $5 OR f.path LIKE $6 ESCAPE '\')`)
	}
	if f.MIME != "" {
		if strings.HasSuffix(f.MIME, "/*") {
			fileWhere = append(fileWhere, `f.mime_type LIKE $7 ESCAPE '\'`)
		} else {
			fileWhere = append(fileWhere, "f.mime_type = $7")
		}
	}
	if f.Uploader != nil {
		fileWhere = append(fileWhere, "f.uploaded_by = $8")
	}
	if f.MinSize != nil {
		fileWhere = append(fileWhere, "f.size_bytes >= $9")
	}
	if f.MaxSize != nil {
		fileWhere = append(fileWhere, "f.size_bytes <= $10")
	}
	if f.Kind == "folder" {
		fileWhere = append(fileWhere, "FALSE")
	}
	if f.Kind == "file" || f.FileOnly() {
		folderWhere = append(folderWhere, "FALSE")
	}
	query := `WITH parameter_types AS (SELECT $1::uuid, $2::text, $3::timestamptz, $4::timestamptz,
		$5::text, $6::text, $7::text, $8::uuid, $9::bigint, $10::bigint, $11::int, $12::int), matches AS MATERIALIZED (
		SELECT 'file'::text AS kind, f.id, f.name FROM files f JOIN folders fo ON fo.id = f.folder_id WHERE ` + strings.Join(fileWhere, " AND ") + `
		UNION ALL
		SELECT 'folder'::text AS kind, f.id, f.name FROM folders f WHERE ` + strings.Join(folderWhere, " AND ") + `
	), page AS (
		SELECT * FROM matches ORDER BY kind DESC, lower(name), name, id LIMIT $11 OFFSET $12
	) SELECT totals.total, page.kind, CASE WHEN page.kind = 'file' THEN to_jsonb(f) WHEN page.kind = 'folder' THEN to_jsonb(d) END
	FROM (SELECT COUNT(*) AS total FROM matches) totals LEFT JOIN page ON TRUE
	LEFT JOIN files f ON page.kind = 'file' AND f.id = page.id
	LEFT JOIN folders d ON page.kind = 'folder' AND d.id = page.id
	ORDER BY page.kind DESC, lower(page.name), page.name, page.id`
	return query
}
