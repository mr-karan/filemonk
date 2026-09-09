package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// IncompleteUploadRepository handles incomplete upload database operations
type IncompleteUploadRepository struct {
	db *DB
}

// NewIncompleteUploadRepository creates a new IncompleteUploadRepository
func NewIncompleteUploadRepository(db *DB) *IncompleteUploadRepository {
	return &IncompleteUploadRepository{db: db}
}

// Create creates a new incomplete upload record
func (r *IncompleteUploadRepository) Create(ctx context.Context, upload *model.IncompleteUpload) error {
	if upload.ConflictPolicy == "" {
		upload.ConflictPolicy = model.UploadConflictError
	}
	if upload.ID == uuid.Nil {
		upload.ID = NewUUID()
	}

	result, err := r.db.Queries.CreateIncompleteUpload(ctx, sqlc.CreateIncompleteUploadParams{
		ID:                 upload.ID,
		ProjectID:          upload.ProjectID,
		FolderID:           upload.FolderID,
		Filename:           upload.Filename,
		SizeBytes:          upload.SizeBytes,
		OffsetBytes:        upload.OffsetBytes,
		MimeType:           upload.MimeType,
		StorageKey:         upload.StorageKey,
		ChecksumState:      upload.ChecksumState,
		TtlDays:            database.IntPtrToInt32(upload.TTLDays),
		UploadedBy:         upload.UploadedBy,
		ConflictPolicy:     string(upload.ConflictPolicy),
		ReplaceFileID:      database.UUIDToNullable(upload.ReplaceFileID),
		ExpectedRevisionID: database.UUIDToNullable(upload.ExpectedRevisionID),
	})
	if err != nil {
		return fmt.Errorf("failed to create incomplete upload: %w", err)
	}
	upload.CreatedAt = database.TimestamptzToTime(result.CreatedAt)
	upload.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)

	return nil
}

// GetByID retrieves an incomplete upload by ID
func (r *IncompleteUploadRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.IncompleteUpload, error) {
	result, err := r.db.Queries.GetIncompleteUploadByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get incomplete upload: %w", err)
	}

	return incompleteUploadToModel(result), nil
}

func incompleteUploadToModel(upload sqlc.IncompleteUpload) *model.IncompleteUpload {
	return &model.IncompleteUpload{
		ReplaceFileID:      database.NullableToUUIDPtr(upload.ReplaceFileID),
		ExpectedRevisionID: database.NullableToUUIDPtr(upload.ExpectedRevisionID),
		ConflictPolicy:     model.UploadConflictPolicy(upload.ConflictPolicy),
		ID:                 upload.ID,
		ProjectID:          upload.ProjectID,
		FolderID:           upload.FolderID,
		Filename:           upload.Filename,
		SizeBytes:          upload.SizeBytes,
		OffsetBytes:        upload.OffsetBytes,
		MimeType:           upload.MimeType,
		StorageKey:         upload.StorageKey,
		ChecksumState:      upload.ChecksumState,
		TTLDays:            database.Int32PtrToInt(upload.TtlDays),
		UploadedBy:         upload.UploadedBy,
		CreatedAt:          database.TimestamptzToTime(upload.CreatedAt),
		UpdatedAt:          database.TimestamptzToTime(upload.UpdatedAt),
	}
}

// ErrOffsetConflict means the session moved under the caller: its lease was
// taken over, its offset advanced, or it no longer exists.
var ErrOffsetConflict = errors.New("upload offset changed concurrently")

// ErrUploadBusy means another request currently holds the upload's lease.
var ErrUploadBusy = errors.New("upload is being written by another request")

// AcquireLease claims exclusive right to write to an upload session for ttl.
//
// Block registration and commits are fenced on the token, but the bytes reach
// object storage before either, so two PATCHes resuming from the same offset
// would both write. The lease covers the storage write too.
//
// The lease lives in a column rather than in an advisory lock so that a large
// chunk does not hold a pooled connection for its whole duration, and it
// expires so that a server killed mid-chunk releases it without operator
// intervention. Expiry is checked against the database clock, not the caller's.
//
// Returns ErrUploadBusy if someone else holds an unexpired lease, and
// ErrOffsetConflict if the session no longer exists.
func (r *IncompleteUploadRepository) AcquireLease(ctx context.Context, id uuid.UUID, ttl time.Duration) (uuid.UUID, error) {
	token := NewUUID()

	n, err := r.db.Queries.AcquireIncompleteUploadLease(ctx, sqlc.AcquireIncompleteUploadLeaseParams{
		ID:         id,
		LeaseToken: database.UUIDToNullable(&token),
		LeaseTtl:   interval(ttl),
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("failed to acquire upload lease: %w", err)
	}

	if n == 0 {
		// Distinguish "held by someone else" from "gone", because the first is
		// worth retrying and the second is not.
		exists, err := r.db.Queries.IncompleteUploadExists(ctx, id)
		if err != nil {
			return uuid.Nil, fmt.Errorf("failed to check upload: %w", err)
		}
		if !exists {
			return uuid.Nil, ErrOffsetConflict
		}
		return uuid.Nil, ErrUploadBusy
	}

	return token, nil
}

// ReleaseLease drops a lease this caller holds. A lease held by someone else,
// which happens when ours expired and was taken over, is left alone.
func (r *IncompleteUploadRepository) ReleaseLease(ctx context.Context, id, token uuid.UUID) error {
	if err := r.db.Queries.ReleaseIncompleteUploadLease(ctx, sqlc.ReleaseIncompleteUploadLeaseParams{
		ID:         id,
		LeaseToken: database.UUIDToNullable(&token),
	}); err != nil {
		return fmt.Errorf("failed to release upload lease: %w", err)
	}
	return nil
}

// Delete removes an incomplete upload record. Its staged blocks cascade and
// their objects are queued for deletion by trigger.
func (r *IncompleteUploadRepository) Delete(ctx context.Context, id uuid.UUID) error {
	n, err := r.db.Queries.DeleteIncompleteUpload(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to delete incomplete upload: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("upload not found")
	}
	return nil
}

// DeleteExpired removes at most limit unleased sessions idle since before
// cutoff and returns their IDs. SKIP LOCKED lets several server processes
// sweep independently.
func (r *IncompleteUploadRepository) DeleteExpired(ctx context.Context, cutoff time.Time, limit int) ([]uuid.UUID, error) {
	if limit <= 0 {
		return nil, nil
	}
	ids, err := r.db.Queries.DeleteExpiredUploads(ctx, sqlc.DeleteExpiredUploadsParams{Cutoff: database.TimeToTimestamptz(cutoff), BatchLimit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("failed to delete expired uploads: %w", err)
	}
	return ids, nil
}
