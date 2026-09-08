package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type SearchUploader struct {
	ID   uuid.UUID
	Name string
}

func (r *FileRepository) SearchUploaders(ctx context.Context, projectID uuid.UUID) ([]SearchUploader, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := r.db.Pool.Query(ctx, `SELECT DISTINCT u.id, u.name FROM files f
		JOIN folders fo ON fo.id = f.folder_id JOIN users u ON u.id = f.uploaded_by
		WHERE fo.project_id = $1 AND f.deleted_at IS NULL AND fo.deleted_at IS NULL
		AND (f.expires_at IS NULL OR f.expires_at > NOW()) ORDER BY u.name, u.id LIMIT 100`, projectID)
	if err != nil {
		return nil, fmt.Errorf("listing project uploaders: %w", err)
	}
	defer rows.Close()
	var uploaders []SearchUploader
	for rows.Next() {
		var uploader SearchUploader
		if err := rows.Scan(&uploader.ID, &uploader.Name); err != nil {
			return nil, fmt.Errorf("reading project uploader: %w", err)
		}
		uploaders = append(uploaders, uploader)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing project uploaders: %w", err)
	}
	return uploaders, nil
}
