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
	"github.com/jackc/pgx/v5/pgxpool"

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
	pool           *pgxpool.Pool
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewReconcilerJob(pool *pgxpool.Pool, storageManager *storage.Manager, logger *slog.Logger) *ReconcilerJob {
	return &ReconcilerJob{
		pool:           pool,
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

	metrics.ReconcilerMissingObjects.Set(float64(missing))
	metrics.ReconcilerStalledUploads.Set(float64(stalled))
	metrics.ReconcilerChecksumMismatches.Set(float64(mismatched))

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
	const q = `
		SELECT f.id, p.id, f.name, f.storage_key, p.storage_backend, f.checksum_sha256
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		JOIN projects p ON p.id = fo.project_id
		WHERE f.created_at < $1
		  AND f.deleted_at IS NULL
		  AND fo.deleted_at IS NULL
		  AND f.checksum_sha256 <> ''
		  AND f.size_bytes BETWEEN 1 AND $2
		ORDER BY random()
		LIMIT $3`

	rows, err := j.pool.Query(ctx, q,
		time.Now().Add(-reconcilerGracePeriod), reconcilerVerifyMaxBytes, ReconcilerVerifyBatch)
	if err != nil {
		return 0, fmt.Errorf("failed to sample files for verification: %w", err)
	}
	defer rows.Close()

	type candidate struct {
		fileRef
		want string
	}

	var sample []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.Name, &c.StorageKey, &c.Backend, &c.want); err != nil {
			return 0, fmt.Errorf("failed to scan a verification candidate: %w", err)
		}
		sample = append(sample, c)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to read verification candidates: %w", err)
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

	return mismatched, nil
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
	const q = `
		SELECT f.id, p.id, f.name, f.storage_key, p.storage_backend
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		JOIN projects p ON p.id = fo.project_id
		WHERE f.created_at < $1
		  AND f.deleted_at IS NULL
		  AND fo.deleted_at IS NULL
		ORDER BY f.created_at DESC
		LIMIT $2`

	rows, err := j.pool.Query(ctx, q, time.Now().Add(-reconcilerGracePeriod), ReconcilerBatchSize)
	if err != nil {
		return 0, fmt.Errorf("failed to list files for reconciliation: %w", err)
	}
	defer rows.Close()

	var refs []fileRef
	for rows.Next() {
		var ref fileRef
		if err := rows.Scan(&ref.ID, &ref.ProjectID, &ref.Name, &ref.StorageKey, &ref.Backend); err != nil {
			return 0, fmt.Errorf("failed to scan file: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to read files: %w", err)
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

	return missing, nil
}

// findStalledUploads reports upload sessions that have made no progress well
// past the point where a client would have given up.
//
// These are the sessions that can never finalize: the ones whose bytes may
// already be in object storage with no row to reference them.
func (j *ReconcilerJob) findStalledUploads(ctx context.Context) (int, error) {
	const q = `
		SELECT COUNT(*) FILTER (WHERE updated_at < $1),
		       COUNT(*) FILTER (WHERE status = 'finalizing' AND updated_at < $2)
		FROM incomplete_uploads`

	var stalled, finalizing int
	err := j.pool.QueryRow(ctx, q,
		time.Now().Add(-24*time.Hour),
		time.Now().Add(-reconcilerGracePeriod),
	).Scan(&stalled, &finalizing)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0, err
		}
		return 0, fmt.Errorf("failed to count stalled uploads: %w", err)
	}

	if stalled > 0 {
		j.logger.Warn("upload sessions stalled for over a day", "count", stalled)
	}

	// Called out separately because it is a different problem. A session in
	// 'finalizing' has every byte in storage and failed somewhere between
	// completing the object and writing the file row — the bytes are paid for
	// and nothing references them. A session merely stalled is one a client
	// walked away from, which the expiry cleanup handles on its own.
	//
	// Past the grace period this is no longer a client that is about to retry.
	if finalizing > 0 {
		j.logger.Error("upload sessions stuck mid-finalization",
			"count", finalizing,
			"detail", "every byte is stored; the object or the file row was never written",
		)
	}

	return stalled, nil
}
