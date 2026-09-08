package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
)

type UploadBlock struct {
	StorageKey string
	Offset     int64
	Size       int64
}

func (r *IncompleteUploadRepository) CompletedFilename(ctx context.Context, id uuid.UUID) (string, error) {
	var name string
	if err := r.db.Pool.QueryRow(ctx, `SELECT filename FROM upload_receipts WHERE id = $1`, id).Scan(&name); err != nil {
		return "", fmt.Errorf("reading completed filename: %w", err)
	}
	return name, nil
}

func (r *IncompleteUploadRepository) GetBlock(ctx context.Context, id uuid.UUID, offset int64) (*UploadBlock, error) {
	var block UploadBlock
	err := r.db.Pool.QueryRow(ctx, `SELECT storage_key, block_offset, size_bytes FROM upload_blocks
		WHERE upload_id = $1 AND block_offset = $2 AND committed`, id, offset).
		Scan(&block.StorageKey, &block.Offset, &block.Size)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading staged block: %w", err)
	}
	return &block, nil
}

// RegisterBlock records the object before I/O. A crash at any later point
// leaves a durable cleanup record, including for unacknowledged writes.
func (r *IncompleteUploadRepository) RegisterBlock(ctx context.Context, id, lease uuid.UUID, block UploadBlock, backend model.StorageBackend) error {
	result, err := r.db.Pool.Exec(ctx, `INSERT INTO upload_blocks
		(storage_key, upload_id, block_offset, size_bytes, storage_backend)
		SELECT $3, id, $4, $5, $6 FROM incomplete_uploads
		WHERE id = $1 AND lease_token = $2 AND lease_expires_at > NOW()`,
		id, lease, block.StorageKey, block.Offset, block.Size, backend)
	if err != nil {
		return fmt.Errorf("registering staged block: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrOffsetConflict
	}
	return nil
}

func (r *IncompleteUploadRepository) CommitBlock(ctx context.Context, id, lease uuid.UUID, expected int64, block UploadBlock, checksum []byte) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning block commit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := tx.Exec(ctx, `UPDATE incomplete_uploads SET offset_bytes = $4, checksum_state = $5
		WHERE id = $1 AND lease_token = $2 AND offset_bytes = $3 AND lease_expires_at > NOW()`,
		id, lease, expected, block.Offset+block.Size, checksum)
	if err != nil {
		return fmt.Errorf("advancing staged offset: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrOffsetConflict
	}
	if _, err := tx.Exec(ctx, `DELETE FROM upload_blocks WHERE upload_id = $1 AND block_offset = $2 AND storage_key <> $3`, id, block.Offset, block.StorageKey); err != nil {
		return fmt.Errorf("replacing staged block: %w", err)
	}
	result, err = tx.Exec(ctx, `UPDATE upload_blocks SET committed = TRUE WHERE upload_id = $1 AND storage_key = $2`, id, block.StorageKey)
	if err != nil {
		return fmt.Errorf("committing staged block: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrOffsetConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing staged progress: %w", err)
	}
	return nil
}

func (r *IncompleteUploadRepository) CompletedSize(ctx context.Context, id, projectID, userID uuid.UUID) (int64, bool, error) {
	var size int64
	err := r.db.Pool.QueryRow(ctx, `SELECT size_bytes FROM upload_receipts
		WHERE id = $1 AND project_id = $2 AND uploaded_by = $3
		AND completed_at > NOW() - INTERVAL '7 days'`, id, projectID, userID).Scan(&size)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("reading upload receipt: %w", err)
	}
	return size, true, nil
}

func (r *IncompleteUploadRepository) CleanupReceipts(ctx context.Context) error {
	_, err := r.db.Pool.Exec(ctx, `DELETE FROM upload_receipts WHERE id IN
		(SELECT id FROM upload_receipts WHERE completed_at < NOW() - INTERVAL '7 days' LIMIT 1000)`)
	if err != nil {
		return fmt.Errorf("cleaning upload receipts: %w", err)
	}
	return nil
}

func (r *IncompleteUploadRepository) RenewLease(ctx context.Context, id, lease uuid.UUID, ttl time.Duration) error {
	result, err := r.db.Pool.Exec(ctx, `UPDATE incomplete_uploads
		SET lease_expires_at = NOW() + $3::interval WHERE id = $1 AND lease_token = $2 AND lease_expires_at > NOW()`, id, lease, ttl.String())
	if err != nil {
		return fmt.Errorf("renewing upload lease: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrOffsetConflict
	}
	return nil
}
