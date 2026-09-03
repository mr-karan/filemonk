package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
)

// UploadPartRepository manages persisted multipart upload part records.
type UploadPartRepository struct {
	db *DB
}

// NewUploadPartRepository creates a new UploadPartRepository.
func NewUploadPartRepository(db *DB) *UploadPartRepository {
	return &UploadPartRepository{db: db}
}

// Upsert inserts or updates a single upload part record.
// If a row with (upload_id, part_number) already exists it is replaced.
func (r *UploadPartRepository) Upsert(ctx context.Context, part *model.UploadPart) error {
	q := `
		INSERT INTO upload_parts (upload_id, part_number, size_bytes, etag)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (upload_id, part_number)
		DO UPDATE SET size_bytes = EXCLUDED.size_bytes, etag = EXCLUDED.etag`

	if _, err := r.db.Pool.Exec(ctx, q,
		part.UploadID, part.PartNumber, part.SizeBytes, part.ETag,
	); err != nil {
		return fmt.Errorf("failed to upsert upload part: %w", err)
	}
	return nil
}

// ListByUploadID returns all parts for a given incomplete upload, ordered by part number.
func (r *UploadPartRepository) ListByUploadID(ctx context.Context, uploadID uuid.UUID) ([]*model.UploadPart, error) {
	q := `
		SELECT upload_id, part_number, size_bytes, etag
		FROM upload_parts
		WHERE upload_id = $1
		ORDER BY part_number ASC`

	rows, err := r.db.Pool.Query(ctx, q, uploadID)
	if err != nil {
		return nil, fmt.Errorf("failed to list upload parts: %w", err)
	}
	defer rows.Close()

	var parts []*model.UploadPart
	for rows.Next() {
		var p model.UploadPart
		if err := rows.Scan(&p.UploadID, &p.PartNumber, &p.SizeBytes, &p.ETag); err != nil {
			return nil, fmt.Errorf("failed to scan upload part: %w", err)
		}
		parts = append(parts, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate upload parts: %w", err)
	}

	return parts, nil
}
