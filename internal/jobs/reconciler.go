package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	ReconcilerJobID       = "storage_reconciler"
	ReconcilerSchedule    = "0 */30 * * * *"
	ReconcilerBatchSize   = 500
	reconcilerGracePeriod = 15 * time.Minute

	// ReconcilerVerifyBatch is how many objects have their bytes re-read and
	// hashed each pass.
	//
	// Small on purpose. Verification is the only part of this job that moves
	// data, and on S3 that is egress billed by the gigabyte — so it samples
	// rather than sweeps. At one pass every thirty minutes this is a few
	// hundred files a day, which on an instance this size comes round often
	// enough to catch corruption long before anyone opens the file, without
	// anybody noticing the cost.
	ReconcilerVerifyBatch = 10

	// reconcilerVerifyMaxBytes skips objects too large to be worth streaming
	// for a sample. A corrupt 4 GiB video is no less corrupt, but reading it
	// every pass would dominate the bill, and the small files it makes room
	// for are where the churn is.
	reconcilerVerifyMaxBytes = int64(64 << 20)
)

// ReconcilerJob finds the two ways the database and the object store drift
// apart, and reports them.
//
// An upload is not one atomic act: bytes go to object storage, then a row is
// written. A process that dies between the two leaves debris, and neither
// side notices on its own:
//
//   - a row whose object is missing lists in the UI and fails on download,
//     which reads to a user as data loss
//   - an object with no row is storage nobody pays attention to and nothing
//     will ever collect
//
// This job only *detects* and reports. It does not delete: an object that
// looks orphaned may belong to an upload still in flight, and a row whose
// object is missing may be recoverable from a backup. Deleting either
// automatically would turn a reporting problem into a data-loss one. The
// numbers are exported as metrics so an operator can alert on them and
// decide.
type ReconcilerJob struct {
	queries        *sqlc.Queries
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewReconcilerJob(pool *pgxpool.Pool, storageManager *storage.Manager, logger *slog.Logger) *ReconcilerJob {
	return &ReconcilerJob{
		queries:        sqlc.New(pool),
		storageManager: storageManager,
		logger:         logger.With("job", ReconcilerJobID),
	}
}

func (j *ReconcilerJob) ID() string {
	return ReconcilerJobID
}

func (j *ReconcilerJob) Description() string {
	return "Reports files whose stored object is missing, and uploads stuck mid-flight"
}

func (j *ReconcilerJob) Schedule() string {
	return ReconcilerSchedule
}

// Run checks recent files against storage and reports anything inconsistent.
func (j *ReconcilerJob) Run(ctx context.Context) (int, error) {
	missing, err := j.findMissingObjects(ctx)
	if err != nil {
		return 0, err
	}

	stalled, err := j.findStalledUploads(ctx)
	if err != nil {
		return missing, err
	}

	mismatched, err := j.verifyChecksums(ctx)
	if err != nil {
		return missing + stalled, err
	}

	metrics.ReconcilerStalledUploads.Set(float64(stalled))

	if missing > 0 || stalled > 0 {
		j.logger.Warn("storage and database disagree",
			"files_missing_objects", missing,
			"stalled_uploads", stalled,
		)
	}

	return missing + stalled + mismatched, nil
}

// verifyChecksums re-reads a sample of objects and checks their bytes against
// the digest recorded when they were uploaded.
//
// Nothing did this before. Every upload path hashes what it receives and stores
// the result on the file row, and that digest was then never compared to
// anything again — a comment in the S3 backend claimed the reconciler checked
// it, and the reconciler only checked that the object existed. So a file whose
// bytes were wrong looked identical to one that was fine, at every layer, for
// as long as it sat there.
//
// That is not hypothetical. The resume path could publish a file padded with
// zeros where its first chunks should have been: exactly the right length, so
// every size check passed, and a stored checksum describing bytes the object no
// longer contained. This is the check that would have said so.
//
// A mismatch is reported, never repaired. The right bytes are not available
// here, and overwriting either side would destroy the evidence needed to
// recover the file from a backup.
func (j *ReconcilerJob) verifyChecksums(ctx context.Context) (int, error) {
	const cursorName = "checksum"
	position, err := j.getCursor(ctx, cursorName)
	if err != nil {
		return 0, err
	}
	rows, err := j.queries.ListFilesForChecksumReconciliation(ctx, sqlc.ListFilesForChecksumReconciliationParams{
		LastCreatedAt: position.LastCreatedAt,
		LastID:        position.LastID,
		Before:        time.Now().Add(-reconcilerGracePeriod),
		MaxSize:       reconcilerVerifyMaxBytes,
		BatchSize:     ReconcilerVerifyBatch,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to sample files for verification: %w", err)
	}

	type candidate struct {
		fileRef
		want string
	}

	sample := make([]candidate, 0, len(rows))
	for _, row := range rows {
		sample = append(sample, candidate{
			fileRef: fileRef{
				ID: row.FileID, ProjectID: row.ProjectID, Name: row.Name,
				StorageKey: row.StorageKey, Backend: model.StorageBackend(row.StorageBackend),
			},
			want: row.ChecksumSha256,
		})
	}

	mismatched := 0
	for _, c := range sample {
		if ctx.Err() != nil {
			return mismatched, ctx.Err()
		}

		backend := j.storageManager.GetBackend(c.Backend)
		if backend == nil {
			continue
		}

		reader, err := backend.Get(ctx, c.StorageKey)
		if err != nil {
			// Absent or unreachable is findMissingObjects' question, not this
			// one. Reporting it here too would double-count the same file.
			j.logger.Debug("could not read an object to verify it",
				"file", c.ID, "error", err)
			continue
		}

		hasher := sha256.New()
		_, copyErr := io.Copy(hasher, reader)
		_ = reader.Close()
		if copyErr != nil {
			j.logger.Debug("could not finish reading an object to verify it",
				"file", c.ID, "error", copyErr)
			continue
		}

		got := hex.EncodeToString(hasher.Sum(nil))
		if got == c.want {
			continue
		}

		mismatched++
		j.logger.Error("stored bytes do not match the checksum recorded at upload",
			"file_id", c.ID,
			"project_id", c.ProjectID,
			"name", c.Name,
			"storage_key", c.StorageKey,
			"recorded", c.want,
			"actual", got,
			"detail", "the file is corrupt or was overwritten; restore it from a backup",
		)
	}

	cursor := sqlc.SaveReconciliationCursorParams{Name: cursorName, Findings: int64(mismatched)}
	if len(rows) == ReconcilerVerifyBatch {
		last := rows[len(rows)-1]
		cursor.LastCreatedAt = database.TimeToTimestamptz(last.CreatedAt)
		cursor.LastID = database.UUIDToNullable(&last.ID)
	}
	return mismatched, j.saveCursor(ctx, cursor, metrics.ReconcilerChecksumMismatches.Set)
}

// fileRef is the minimum needed to check one file against storage.
type fileRef struct {
	ID         uuid.UUID
	ProjectID  uuid.UUID
	Name       string
	StorageKey string
	Backend    model.StorageBackend
}

// findMissingObjects reports rows whose object storage no longer has.
//
// Only files older than the grace period are checked: a file written
// moments ago may still be settling, and on an eventually-consistent store a
// HEAD can briefly miss an object that exists.
//
// Trashed rows are skipped. What this job reports is "a file a user can see
// will fail to download", and a file in the trash is one nobody can see; its
// object is still expected to be there, but an alert about it is noise about
// something already deleted.
func (j *ReconcilerJob) findMissingObjects(ctx context.Context) (int, error) {
	const cursorName = "missing_objects"
	position, err := j.getCursor(ctx, cursorName)
	if err != nil {
		return 0, err
	}
	rows, err := j.queries.ListFilesForMissingObjectReconciliation(ctx, sqlc.ListFilesForMissingObjectReconciliationParams{
		LastCreatedAt: position.LastCreatedAt,
		LastID:        position.LastID,
		Before:        time.Now().Add(-reconcilerGracePeriod),
		BatchSize:     ReconcilerBatchSize,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to list files for reconciliation: %w", err)
	}

	refs := make([]fileRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, fileRef{
			ID: row.FileID, ProjectID: row.ProjectID, Name: row.Name,
			StorageKey: row.StorageKey, Backend: model.StorageBackend(row.StorageBackend),
		})
	}

	missing := 0
	for _, ref := range refs {
		// Respect cancellation: this walks every recent file and a shutdown
		// should not have to wait for the whole batch.
		if ctx.Err() != nil {
			return missing, ctx.Err()
		}

		backend := j.storageManager.GetBackend(ref.Backend)
		if backend == nil {
			continue
		}

		exists, err := backend.Exists(ctx, ref.StorageKey)
		if err != nil {
			// A storage error is not evidence of absence; skip rather than
			// report a file as missing because the store was unreachable.
			j.logger.Debug("could not check object", "file", ref.ID, "error", err)
			continue
		}

		if !exists {
			missing++
			j.logger.Error("file row has no object in storage",
				"file_id", ref.ID,
				"project_id", ref.ProjectID,
				"name", ref.Name,
				"storage_key", ref.StorageKey,
			)
		}
	}

	cursor := sqlc.SaveReconciliationCursorParams{Name: cursorName, Findings: int64(missing)}
	if len(rows) == ReconcilerBatchSize {
		last := rows[len(rows)-1]
		cursor.LastCreatedAt = database.TimeToTimestamptz(last.CreatedAt)
		cursor.LastID = database.UUIDToNullable(&last.ID)
	}
	return missing, j.saveCursor(ctx, cursor, metrics.ReconcilerMissingObjects.Set)
}

// findStalledUploads reports upload sessions that have made no progress well
// past the point where a client would have given up.
//
// These are the sessions that can never finalize: the ones whose bytes may
// already be in object storage with no row to reference them.
func (j *ReconcilerJob) findStalledUploads(ctx context.Context) (int, error) {
	counts, err := j.queries.CountStalledUploads(ctx, sqlc.CountStalledUploadsParams{
		StalledBefore:    database.TimeToTimestamptz(time.Now().Add(-24 * time.Hour)),
		FinalizingBefore: database.TimeToTimestamptz(time.Now().Add(-reconcilerGracePeriod)),
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0, err
		}
		return 0, fmt.Errorf("failed to count stalled uploads: %w", err)
	}

	if counts.Stalled > 0 {
		j.logger.Warn("upload sessions stalled for over a day", "count", counts.Stalled)
	}

	// Called out separately because it is a different problem. A session with
	// every byte staged and no file has failed publication, or lost the client
	// that would have asked for it again; the staged bytes are paid for and
	// nothing references them. A session merely stalled is one a client walked
	// away from, which the expiry cleanup handles on its own.
	//
	// Past the grace period this is no longer a client that is about to retry.
	if counts.Finalizing > 0 {
		j.logger.Error("upload sessions stuck mid-finalization",
			"count", counts.Finalizing,
			"detail", "every byte is stored; the object or the file row was never written",
		)
	}

	return int(counts.Stalled), nil
}

func (j *ReconcilerJob) getCursor(ctx context.Context, name string) (sqlc.GetReconciliationCursorRow, error) {
	cursor, err := j.queries.GetReconciliationCursor(ctx, name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return cursor, fmt.Errorf("failed to load reconciliation cursor %q: %w", name, err)
	}
	return cursor, nil
}

func (j *ReconcilerJob) saveCursor(ctx context.Context, cursor sqlc.SaveReconciliationCursorParams, report func(float64)) error {
	total, err := j.queries.SaveReconciliationCursor(ctx, cursor)
	if err != nil {
		return fmt.Errorf("failed to save reconciliation cursor %q: %w", cursor.Name, err)
	}
	report(float64(total))
	return nil
}
