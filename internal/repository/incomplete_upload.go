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
	query := `
		INSERT INTO incomplete_uploads (
			id, project_id, folder_id, filename, size_bytes, offset_bytes, mime_type, storage_key,
			multipart_upload_id, part_size, checksum_state, ttl_days, uploaded_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING created_at, updated_at`

	if upload.ID == uuid.Nil {
		upload.ID = uuid.New()
	}

	err := r.db.Pool.QueryRow(ctx, query,
		upload.ID, upload.ProjectID, upload.FolderID, upload.Filename, upload.SizeBytes,
		upload.OffsetBytes, upload.MimeType, upload.StorageKey,
		upload.MultipartUploadID, upload.PartSize, upload.ChecksumState, upload.TTLDays, upload.UploadedBy,
	).Scan(&upload.CreatedAt, &upload.UpdatedAt)
	if err != nil {
		return fmt.Errorf("failed to create incomplete upload: %w", err)
	}

	return nil
}

// GetByID retrieves an incomplete upload by ID
func (r *IncompleteUploadRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.IncompleteUpload, error) {
	query := `
		SELECT id, project_id, folder_id, filename, size_bytes, offset_bytes, mime_type, storage_key,
			   multipart_upload_id, part_size, checksum_state, ttl_days, uploaded_by,
			   status, created_at, updated_at
		FROM incomplete_uploads
		WHERE id = $1`

	var upload model.IncompleteUpload
	err := r.db.Pool.QueryRow(ctx, query, id).Scan(
		&upload.ID, &upload.ProjectID, &upload.FolderID, &upload.Filename, &upload.SizeBytes,
		&upload.OffsetBytes, &upload.MimeType, &upload.StorageKey, &upload.MultipartUploadID,
		&upload.PartSize, &upload.ChecksumState, &upload.TTLDays, &upload.UploadedBy,
		&upload.Status, &upload.CreatedAt, &upload.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get incomplete upload: %w", err)
	}

	return &upload, nil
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
	query := `
		UPDATE incomplete_uploads
		SET offset_bytes = $3, checksum_state = $4
		WHERE id = $1 AND offset_bytes = $2 AND lease_token = $5`

	tag, err := r.db.Pool.Exec(ctx, query, id, expectedOffset, newOffset, checksumState, token)
	if err != nil {
		return fmt.Errorf("failed to update upload offset: %w", err)
	}

	if tag.RowsAffected() == 0 {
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
	const q = `
		UPDATE incomplete_uploads
		SET offset_bytes = 0, checksum_state = NULL
		WHERE id = $1 AND lease_token = $2`

	tag, err := r.db.Pool.Exec(ctx, q, id, token)
	if err != nil {
		return fmt.Errorf("failed to reset upload progress: %w", err)
	}
	if tag.RowsAffected() == 0 {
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
	token := uuid.New()

	query := `
		UPDATE incomplete_uploads
		SET lease_token = $2, lease_expires_at = NOW() + $3::interval
		WHERE id = $1
		  AND (lease_token IS NULL OR lease_expires_at IS NULL OR lease_expires_at < NOW())`

	tag, err := r.db.Pool.Exec(ctx, query, id, token, ttl.String())
	if err != nil {
		return uuid.Nil, fmt.Errorf("failed to acquire upload lease: %w", err)
	}

	if tag.RowsAffected() == 0 {
		// Distinguish "held by someone else" from "gone", because the first is
		// worth retrying and the second is not.
		var exists bool
		if err := r.db.Pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM incomplete_uploads WHERE id = $1)`, id,
		).Scan(&exists); err != nil {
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
	query := `
		UPDATE incomplete_uploads
		SET lease_token = NULL, lease_expires_at = NULL
		WHERE id = $1 AND lease_token = $2`

	if _, err := r.db.Pool.Exec(ctx, query, id, token); err != nil {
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
	query := `
		UPDATE incomplete_uploads
		SET status = 'finalizing'
		WHERE id = $1 AND lease_token = $2 AND offset_bytes = $3`

	tag, err := r.db.Pool.Exec(ctx, query, id, token, expectedOffset)
	if err != nil {
		return fmt.Errorf("failed to begin finalizing upload: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrOffsetConflict
	}
	return nil
}

// Delete removes an incomplete upload record
func (r *IncompleteUploadRepository) Delete(ctx context.Context, id uuid.UUID) error {
	query := `DELETE FROM incomplete_uploads WHERE id = $1`
	result, err := r.db.Pool.Exec(ctx, query, id)
	if err != nil {
		return fmt.Errorf("failed to delete incomplete upload: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("upload not found")
	}
	return nil
}

// DeleteExpired removes expired uploads and returns them, so the caller can
// clean up whatever each one left in storage.
//
// The status is part of that: a session deleted while 'finalizing' may have a
// finished object behind it, and for a multipart upload the abort the caller
// would otherwise perform is a no-op against an upload id that completing
// already spent. Without the status the caller cannot tell that case from a
// half-sent upload, and the bytes stay in the bucket with the only record of
// them gone.
func (r *IncompleteUploadRepository) DeleteExpired(ctx context.Context, cutoff time.Time) ([]*model.IncompleteUpload, error) {
	query := `
		DELETE FROM incomplete_uploads
		WHERE updated_at < $1
		RETURNING id, project_id, storage_key, multipart_upload_id, status`

	rows, err := r.db.Pool.Query(ctx, query, cutoff)
	if err != nil {
		return nil, fmt.Errorf("failed to delete expired uploads: %w", err)
	}
	defer rows.Close()

	var uploads []*model.IncompleteUpload
	for rows.Next() {
		var upload model.IncompleteUpload
		if err := rows.Scan(&upload.ID, &upload.ProjectID, &upload.StorageKey, &upload.MultipartUploadID, &upload.Status); err != nil {
			return nil, fmt.Errorf("failed to scan expired upload id: %w", err)
		}
		uploads = append(uploads, &upload)
	}

	return uploads, nil
}
