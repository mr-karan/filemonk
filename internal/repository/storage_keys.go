package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// The query a delete path uses to learn which objects it is about to strand.
//
// Every other file listing in this package hides expired and trashed rows,
// because both are gone as far as a user is concerned. A deletion must not:
// once the row is cascaded away nothing remembers the key, so a file that
// expired before the ttl reaper got to it — or one sitting in the trash
// waiting out its retention — would leave its bytes in the bucket with nothing
// in the database pointing at them: unfindable, unbilled to any project, and
// invisible to the reconciler, which only walks rows. That is why this query
// filters on neither expires_at nor deleted_at.

// ListStorageKeys returns the storage key of every file in a project,
// including files whose TTL has already passed and files in the trash.
func (r *ProjectRepository) ListStorageKeys(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	const q = `
		SELECT f.storage_key
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.project_id = $1`

	rows, err := r.db.Pool.Query(ctx, q, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list project storage keys: %w", err)
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("failed to scan storage key: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read project storage keys: %w", err)
	}
	return keys, nil
}
