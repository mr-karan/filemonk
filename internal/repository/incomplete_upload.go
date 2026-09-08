package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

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
		MultipartUploadID:  upload.MultipartUploadID,
		PartSize:           upload.PartSize,
		ChecksumState:      upload.ChecksumState,
		TtlDays:            database.IntPtrToInt32(upload.TTLDays),
		UploadedBy:         upload.UploadedBy,
		Staged:             upload.Staged,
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
		Staged:             upload.Staged,
		ID:                 upload.ID,
		ProjectID:          upload.ProjectID,
		FolderID:           upload.FolderID,
		Filename:           upload.Filename,
		SizeBytes:          upload.SizeBytes,
		OffsetBytes:        upload.OffsetBytes,
		MimeType:           upload.MimeType,
		StorageKey:         upload.StorageKey,
		MultipartUploadID:  upload.MultipartUploadID,
		PartSize:           upload.PartSize,
		ChecksumState:      upload.ChecksumState,
		TTLDays:            database.Int32PtrToInt(upload.TtlDays),
		UploadedBy:         upload.UploadedBy,
		Status:             upload.Status,
		CreatedAt:          database.TimestamptzToTime(upload.CreatedAt),
		UpdatedAt:          database.TimestamptzToTime(upload.UpdatedAt),
	}
}

// ErrOffsetConflict means the upload advanced under the caller: another
// request wrote to this session between the offset being read and this
// update.
var ErrOffsetConflict = errors.New("upload offset changed concurrently")

// AdvanceOffset moves an upload from expectedOffset to newOffset.
//
// The compare-and-swap on expectedOffset is what makes concurrent PATCHes
// safe. Without it, two requests resuming from the same offset would both
// write their bytes and both record their own end position — leaving the
// stored offset and checksum describing only one of them while the object
// held an interleaving of both.
//
// Returns ErrOffsetConflict when another writer got there first; the caller
// should answer 409, which is what TUS clients expect.
// The swap is scoped to the lease as well as the offset. A lease can expire
// mid-chunk and be taken over; without the token in the predicate the original
// holder could still land its offset and checksum after the new holder had
// moved on, leaving the row describing bytes other than the ones in storage.
// With it, a superseded writer is refused outright.
func (r *IncompleteUploadRepository) AdvanceOffset(ctx context.Context, id, token uuid.UUID, expectedOffset, newOffset int64, checksumState []byte) error {
	n, err := r.db.Queries.AdvanceIncompleteUploadOffset(ctx, sqlc.AdvanceIncompleteUploadOffsetParams{
		ID:             id,
		ExpectedOffset: expectedOffset,
		NewOffset:      newOffset,
		ChecksumState:  checksumState,
		LeaseToken:     database.UUIDToNullable(&token),
	})
	if err != nil {
		return fmt.Errorf("failed to update upload offset: %w", err)
	}

	if n == 0 {
		// Either the session is gone or its offset moved. Both mean this
		// request must not claim success.
		return ErrOffsetConflict
	}

	return nil
}

// ResetProgress rewinds a session to the beginning, discarding the offset and
// the running checksum.
//
// For when the bytes a session's offset refers to are gone. The offset lives in
// Postgres and, for a local-backend upload, the partially assembled file lives
// on the server's disk — two stores with different lifetimes. A container
// restart, a tmpfs /tmp, a tmp-reaper, or simply a second replica picking up
// the next chunk all leave the database claiming progress that the disk cannot
// account for.
//
// Rewinding is the only honest answer: the prefix is unrecoverable, so the
// client has to send it again. The alternative is to trust the offset and write
// the next chunk at it, which produces a file that is the right length, passes
// every size check, and is silently full of zeros where the missing prefix was.
//
// Lease-scoped like AdvanceOffset, so a request that has lost its lease cannot
// rewind a session another request is actively writing.
func (r *IncompleteUploadRepository) ResetProgress(ctx context.Context, id, token uuid.UUID) error {
	n, err := r.db.Queries.ResetIncompleteUploadProgress(ctx, sqlc.ResetIncompleteUploadProgressParams{
		ID:         id,
		LeaseToken: database.UUIDToNullable(&token),
	})
	if err != nil {
		return fmt.Errorf("failed to reset upload progress: %w", err)
	}
	if n == 0 {
		return ErrOffsetConflict
	}

	return nil
}

// ErrUploadBusy means another request currently holds the upload's lease.
var ErrUploadBusy = errors.New("upload is being written by another request")

// AcquireLease claims exclusive right to write to an upload session for ttl.
//
// Compare-and-swap on the offset protects the database row, but the bytes go
// to object storage *before* the swap is attempted. Two PATCHes resuming from
// the same offset therefore both write to the store, and for a multipart
// upload both derive the same part number from that offset — so the store
// keeps whichever finished last, which need not be the one whose ETag and
// checksum the winning swap recorded. The lease covers the storage write too.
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
		LeaseTtl:   pgtype.Interval{Microseconds: ttl.Microseconds(), Valid: true},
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

// ReleaseLease drops a lease this caller holds. A lease held by someone else —
// which happens when ours expired and was taken over — is left alone.
func (r *IncompleteUploadRepository) ReleaseLease(ctx context.Context, id, token uuid.UUID) error {
	if err := r.db.Queries.ReleaseIncompleteUploadLease(ctx, sqlc.ReleaseIncompleteUploadLeaseParams{
		ID:         id,
		LeaseToken: database.UUIDToNullable(&token),
	}); err != nil {
		return fmt.Errorf("failed to release upload lease: %w", err)
	}
	return nil
}

// BeginFinalizing records that every byte is in storage and the session has
// moved on to completing the object and writing the file row.
//
// The offset used to be advanced to size_bytes before any of that, so a
// failure part-way left the session at a terminal offset with no object and no
// row: a client resuming from it had nothing left to send and no way to
// recover. The offset now advances only once finalization has succeeded, and
// this status is what marks the window in between — a session found in it has
// all its bytes and needs completing, not re-uploading.
func (r *IncompleteUploadRepository) BeginFinalizing(ctx context.Context, id, token uuid.UUID, expectedOffset int64) error {
	// Deliberately not restricted to status = 'uploading'. A client whose
	// finalization failed re-sends the last chunk and arrives here again;
	// refusing the second attempt because the first had already set the status
	// would replace one stuck state with another.
	//
	// checksum_state is deliberately NOT written here. The invariant that makes
	// resumption work is that the stored state describes exactly offset_bytes
	// bytes, and this call leaves the offset where it was. Saving the state
	// that includes the final chunk while leaving the offset before it broke
	// that: a retry restored a hash already containing the last chunk, hashed
	// the resent chunk on top of it, and published a checksum for
	// first||final||final over bytes that were merely first||final. The final
	// checksum comes from the in-memory hasher in the same request, so nothing
	// needs it persisted.
	n, err := r.db.Queries.BeginIncompleteUploadFinalizing(ctx, sqlc.BeginIncompleteUploadFinalizingParams{
		ID:             id,
		LeaseToken:     database.UUIDToNullable(&token),
		ExpectedOffset: expectedOffset,
	})
	if err != nil {
		return fmt.Errorf("failed to begin finalizing upload: %w", err)
	}
	if n == 0 {
		return ErrOffsetConflict
	}
	return nil
}

// Delete removes an incomplete upload record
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

// ClaimedIncompleteUpload is an expired session reserved for cleanup, along
// with the backend that owns its partial object.
type ClaimedIncompleteUpload struct {
	Upload  model.IncompleteUpload
	Backend model.StorageBackend
}

// ClaimExpired reserves at most limit expired sessions for cleanup. The row is
// deliberately retained until the cleanup succeeds: it is the durable retry
// record for an incomplete multipart upload or an orphaned finalized object.
// SKIP LOCKED lets multiple server processes clean independently without
// waiting on each other.
func (r *IncompleteUploadRepository) ClaimExpired(
	ctx context.Context,
	cutoff time.Time,
	limit int,
	leaseTTL time.Duration,
) ([]ClaimedIncompleteUpload, uuid.UUID, error) {
	if limit <= 0 {
		return nil, uuid.Nil, nil
	}

	token := NewUUID()
	rows, err := r.db.Queries.ClaimExpiredUploads(ctx, sqlc.ClaimExpiredUploadsParams{
		Cutoff:     database.TimeToTimestamptz(cutoff),
		BatchLimit: int32(limit),
		LeaseToken: database.UUIDToNullable(&token),
		LeaseTtl:   pgtype.Interval{Microseconds: leaseTTL.Microseconds(), Valid: true},
	})
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("failed to claim expired uploads: %w", err)
	}

	var uploads []ClaimedIncompleteUpload
	for _, row := range rows {
		var claimed ClaimedIncompleteUpload
		claimed.Upload.ID = row.ID
		claimed.Upload.ProjectID = row.ProjectID
		claimed.Upload.StorageKey = row.StorageKey
		claimed.Upload.MultipartUploadID = row.MultipartUploadID
		claimed.Upload.Status = row.Status
		claimed.Backend = model.StorageBackend(row.StorageBackend)
		uploads = append(uploads, claimed)
	}
	return uploads, token, nil
}

// DeleteClaimed removes a session only after its owner has cleaned all storage
// state. If a process dies or cleanup fails, the lease eventually expires and
// another worker can retry from the still-present row.
func (r *IncompleteUploadRepository) DeleteClaimed(ctx context.Context, id, token uuid.UUID) error {
	n, err := r.db.Queries.DeleteClaimedUpload(ctx, sqlc.DeleteClaimedUploadParams{
		ID:         id,
		LeaseToken: database.UUIDToNullable(&token),
	})
	if err != nil {
		return fmt.Errorf("failed to delete cleaned upload: %w", err)
	}
	if n == 0 {
		return ErrOffsetConflict
	}
	return nil
}
