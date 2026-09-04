package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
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
	if err := r.db.Queries.UpsertUploadPart(ctx, sqlc.UpsertUploadPartParams{UploadID: part.UploadID, PartNumber: int32(part.PartNumber), SizeBytes: part.SizeBytes, Etag: part.ETag}); err != nil {
		return fmt.Errorf("failed to upsert upload part: %w", err)
	}
	return nil
}

// ListByUploadID returns all parts for a given incomplete upload, ordered by part number.
func (r *UploadPartRepository) ListByUploadID(ctx context.Context, uploadID uuid.UUID) ([]*model.UploadPart, error) {
	rows, err := r.db.Queries.ListUploadParts(ctx, uploadID)
	if err != nil {
		return nil, fmt.Errorf("failed to list upload parts: %w", err)
	}
	var parts []*model.UploadPart
	for _, row := range rows {
		parts = append(parts, &model.UploadPart{UploadID: row.UploadID, PartNumber: int(row.PartNumber), SizeBytes: row.SizeBytes, ETag: row.Etag})
	}
	return parts, nil
}
