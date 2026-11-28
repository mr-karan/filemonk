package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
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

// reconciler finds the two ways the database and the object store drift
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
type reconciler struct {
	store          *repository.JobRepository
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewReconcilerJob(store *repository.JobRepository, storageManager *storage.Manager, logger *slog.Logger) Job {
	const id = "storage_reconciler"
	worker := reconciler{
		store:          store,
		storageManager: storageManager,
		logger:         logger.With("job", id),
	}
	return Job{
		ID:          id,
		Description: "Reports missing storage objects, stalled uploads and checksum mismatches",
		Schedule:    "0 */30 * * * *",
		Run:         worker.run,
	}
}

// run checks recent files against storage and reports anything inconsistent.
func (j *reconciler) run(ctx context.Context) (int, error) {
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
func (j *reconciler) verifyChecksums(ctx context.Context) (int, error) {
	return j.scan(ctx, "checksum", ReconcilerVerifyBatch,
		func(ctx context.Context, after repository.ReconciliationCursor, before time.Time, limit int) ([]repository.ReconciliationCandidate, error) {
			return j.store.ChecksumCandidates(ctx, after, before, reconcilerVerifyMaxBytes, limit)
		},
		j.checkChecksum, metrics.ReconcilerChecksumMismatches.Set,
	)
}

func (j *reconciler) checkChecksum(ctx context.Context, backend storage.Backend, c repository.ReconciliationCandidate) bool {
	reader, err := backend.Get(ctx, c.StorageKey)
	if err != nil {
		// Absent or unreachable is findMissingObjects' question, not this
		// one. Reporting it here too would double-count the same file.
		j.logger.Debug("could not read an object to verify it",
			"file", c.FileID, "error", err)
		return false
	}

	hasher := sha256.New()
	_, copyErr := io.Copy(hasher, reader)
	_ = reader.Close()
	if copyErr != nil {
		j.logger.Debug("could not finish reading an object to verify it",
			"file", c.FileID, "error", copyErr)
		return false
	}

	got := hex.EncodeToString(hasher.Sum(nil))
	if got == c.ChecksumSHA256 {
		return false
	}

	j.logger.Error("stored bytes do not match the checksum recorded at upload",
		"file_id", c.FileID,
		"project_id", c.ProjectID,
		"name", c.Name,
		"storage_key", c.StorageKey,
		"recorded", c.ChecksumSHA256,
		"actual", got,
		"detail", "the file is corrupt or was overwritten; restore it from a backup",
	)
	return true
}

// findMissingObjects compares file references with the storage backend.
// Only files older than the grace period are checked: a file written
// moments ago may still be settling, and on an eventually-consistent store a
// HEAD can briefly miss an object that exists.
//
// Trashed rows are skipped. What this job reports is "a file a user can see
// will fail to download", and a file in the trash is one nobody can see; its
// object is still expected to be there, but an alert about it is noise about
// something already deleted.
func (j *reconciler) findMissingObjects(ctx context.Context) (int, error) {
	return j.scan(ctx, "missing_objects", ReconcilerBatchSize,
		j.store.MissingObjectCandidates, j.checkMissing, metrics.ReconcilerMissingObjects.Set)
}

func (j *reconciler) checkMissing(ctx context.Context, backend storage.Backend, ref repository.ReconciliationCandidate) bool {
	exists, err := backend.Exists(ctx, ref.StorageKey)
	if err != nil {
		// An unavailable store gives no evidence that the object is missing.
		j.logger.Debug("could not check object", "file", ref.FileID, "error", err)
		return false
	}
	if exists {
		return false
	}

	j.logger.Error("file row has no object in storage",
		"file_id", ref.FileID,
		"project_id", ref.ProjectID,
		"name", ref.Name,
		"storage_key", ref.StorageKey,
	)
	return true
}

func (j *reconciler) scan(
	ctx context.Context,
	name string,
	batch int,
	fetch func(context.Context, repository.ReconciliationCursor, time.Time, int) ([]repository.ReconciliationCandidate, error),
	check func(context.Context, storage.Backend, repository.ReconciliationCandidate) bool,
	report func(float64),
) (int, error) {
	position, err := j.store.ReconciliationCursor(ctx, name)
	if err != nil {
		return 0, err
	}
	rows, err := fetch(ctx, position, time.Now().Add(-reconcilerGracePeriod), batch)
	if err != nil {
		return 0, err
	}

	findings := 0
	var unavailable map[model.StorageBackend]bool
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return findings, err
		}
		backend := j.storageManager.GetBackend(row.StorageBackend)
		if backend == nil {
			if unavailable == nil {
				unavailable = make(map[model.StorageBackend]bool)
			}
			if !unavailable[row.StorageBackend] {
				j.logger.Warn("reconciliation skipped objects on an unregistered backend", "backend", row.StorageBackend, "scan", name)
				unavailable[row.StorageBackend] = true
			}
			continue
		}
		if check(ctx, backend, row) {
			findings++
		}
	}

	var cursor repository.ReconciliationCursor
	if len(rows) == batch {
		cursor = rows[len(rows)-1].Position
	}
	total, err := j.store.SaveReconciliationCursor(ctx, name, cursor, findings)
	if err != nil {
		return findings, err
	}
	report(float64(total))
	return findings, nil
}

// findStalledUploads reports upload sessions that have made no progress well
// past the point where a client would have given up.
//
// These are the sessions that can never finalize: the ones whose bytes may
// already be in object storage with no row to reference them.
func (j *reconciler) findStalledUploads(ctx context.Context) (int, error) {
	stalled, finalizing, err := j.store.CountStalledUploads(ctx, time.Now().Add(-24*time.Hour), time.Now().Add(-reconcilerGracePeriod))
	if err != nil {
		return 0, err
	}

	if stalled > 0 {
		j.logger.Warn("upload sessions stalled for over a day", "count", stalled)
	}

	// Called out separately because it is a different problem. A session with
	// every byte staged and no file has failed publication, or lost the client
	// that would have asked for it again; the staged bytes are paid for and
	// nothing references them. A session merely stalled is one a client walked
	// away from, which the expiry cleanup handles on its own.
	//
	// Past the grace period this is no longer a client that is about to retry.
	if finalizing > 0 {
		j.logger.Error("upload sessions stuck mid-finalization",
			"count", finalizing,
			"detail", "every byte is stored; the object or the file row was never written",
		)
	}

	return int(stalled), nil
}
