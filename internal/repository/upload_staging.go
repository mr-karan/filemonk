package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// UploadReceiptRetention bounds how long a completed upload keeps answering
// HEAD and PATCH with its final offset, so a client that lost the last
// response can still learn the upload finished.
const UploadReceiptRetention = 7 * 24 * time.Hour

type UploadBlock struct {
	StorageKey string
	Offset     int64
	Size       int64
}

type UploadReceipt struct {
	SizeBytes int64
	Filename  string
	FileID    uuid.UUID
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// CompletedUpload returns the receipt for a finished upload, or nil when the
// upload is unknown, belongs to someone else, or has aged out.
func (r *IncompleteUploadRepository) CompletedUpload(ctx context.Context, id, projectID, userID uuid.UUID) (*UploadReceipt, error) {
	row, err := r.db.Queries.GetUploadReceipt(ctx, sqlc.GetUploadReceiptParams{ID: id, ProjectID: projectID, UploadedBy: userID, Retention: interval(UploadReceiptRetention)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading upload receipt: %w", err)
	}
	return &UploadReceipt{SizeBytes: row.SizeBytes, Filename: row.Filename, FileID: row.FileID}, nil
}

func (r *IncompleteUploadRepository) CleanupReceipts(ctx context.Context) error {
	if err := r.db.Queries.DeleteExpiredUploadReceipts(ctx, interval(UploadReceiptRetention)); err != nil {
		return fmt.Errorf("cleaning upload receipts: %w", err)
	}
	return nil
}

func (r *IncompleteUploadRepository) GetBlock(ctx context.Context, id uuid.UUID, offset int64) (*UploadBlock, error) {
	row, err := r.db.Queries.GetCommittedUploadBlock(ctx, sqlc.GetCommittedUploadBlockParams{UploadID: id, BlockOffset: offset})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading staged block: %w", err)
	}
	return &UploadBlock{StorageKey: row.StorageKey, Offset: row.BlockOffset, Size: row.SizeBytes}, nil
}

// RegisterBlock records the object before I/O. A crash at any later point
// leaves a durable cleanup record, including for unacknowledged writes.
func (r *IncompleteUploadRepository) RegisterBlock(ctx context.Context, id, lease uuid.UUID, block UploadBlock, backend model.StorageBackend) error {
	n, err := r.db.Queries.RegisterUploadBlock(ctx, sqlc.RegisterUploadBlockParams{
		StorageKey: block.StorageKey, BlockOffset: block.Offset, SizeBytes: block.Size, StorageBackend: string(backend),
		ID: id, LeaseToken: UUIDToNullable(&lease),
	})
	if err != nil {
		return fmt.Errorf("registering staged block: %w", err)
	}
	if n != 1 {
		return ErrOffsetConflict
	}
	return nil
}

var errReservationExpired = errors.New("upload reservation expired")

func (r *IncompleteUploadRepository) CommitBlock(ctx context.Context, id, lease uuid.UUID, expected int64, block UploadBlock, checksum []byte) error {
	err := r.commitBlock(ctx, id, lease, expected, block, checksum)
	if !errors.Is(err, errReservationExpired) {
		return err
	}
	// Reclaiming the capacity needs the project lock, which comes before any
	// row lock, so the commit starts again. Blocks in time never wait for it.
	upload, err := r.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if upload == nil {
		return ErrOffsetConflict
	}
	return r.db.mutateProject(ctx, upload.ProjectID, true, func(m *projectMutation) error {
		return m.commitBlock(ctx, id, lease, expected, block, checksum)
	})
}

func (r *IncompleteUploadRepository) commitBlock(ctx context.Context, id, lease uuid.UUID, expected int64, block UploadBlock, checksum []byte) error {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("beginning block commit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m := projectMutation{q: queries}
	if err := m.commitBlock(ctx, id, lease, expected, block, checksum); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing staged progress: %w", err)
	}
	return nil
}

func (m *projectMutation) commitBlock(ctx context.Context, id, lease uuid.UUID, expected int64, block UploadBlock, checksum []byte) error {
	queries, token := m.q, UUIDToNullable(&lease)
	hold, err := queries.LockUploadQuotaReservation(ctx, sqlc.LockUploadQuotaReservationParams{ID: id, LeaseToken: token})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOffsetConflict
	}
	if err != nil {
		return fmt.Errorf("locking upload reservation: %w", err)
	}
	if hold.QuotaReservedBytes > 0 {
		// Serialize progress with competing quota checks. A session that
		// resumes after its reservation expired must reclaim the capacity.
		if err := m.lockQuotaOwners(ctx, []uuid.UUID{hold.UploadedBy}); err != nil {
			return err
		}
		expired, err := queries.UploadQuotaReservationExpired(ctx, id)
		if err != nil {
			return fmt.Errorf("checking upload reservation expiry: %w", err)
		}
		if expired {
			if m.projectID == uuid.Nil {
				return errReservationExpired
			}
			write := WriteQuotaReservation{}
			if hold.ReplaceFileID.Valid {
				write.Revision = &RevisionReservation{
					FileID: hold.ReplaceFileID.Bytes, ExpectedRevisionID: hold.ExpectedRevisionID.Bytes, VersionLimit: m.versionLimit,
				}
			}
			if _, err := m.checkWriteQuota(ctx, hold.UploadedBy, hold.SizeBytes, write, uploadReservation{uploadID: &id}); err != nil {
				return err
			}
		}
	}
	n, err := queries.AdvanceStagedUploadOffset(ctx, sqlc.AdvanceStagedUploadOffsetParams{
		ID: id, LeaseToken: token, ExpectedOffset: expected, NewOffset: block.Offset + block.Size, ChecksumState: checksum,
	})
	if err != nil {
		return fmt.Errorf("advancing staged offset: %w", err)
	}
	if n != 1 {
		return ErrOffsetConflict
	}
	if err := queries.DeleteSupersededUploadBlocks(ctx, sqlc.DeleteSupersededUploadBlocksParams{UploadID: id, BlockOffset: block.Offset, StorageKey: block.StorageKey}); err != nil {
		return fmt.Errorf("replacing staged block: %w", err)
	}
	n, err = queries.CommitUploadBlock(ctx, sqlc.CommitUploadBlockParams{UploadID: id, StorageKey: block.StorageKey})
	if err != nil {
		return fmt.Errorf("committing staged block: %w", err)
	}
	if n != 1 {
		return ErrOffsetConflict
	}
	return nil
}

func (r *IncompleteUploadRepository) RenewLease(ctx context.Context, id, lease uuid.UUID, ttl time.Duration) error {
	n, err := r.db.Queries.RenewIncompleteUploadLease(ctx, sqlc.RenewIncompleteUploadLeaseParams{ID: id, LeaseToken: UUIDToNullable(&lease), LeaseTtl: interval(ttl)})
	if err != nil {
		return fmt.Errorf("renewing upload lease: %w", err)
	}
	if n != 1 {
		return ErrOffsetConflict
	}
	return nil
}
