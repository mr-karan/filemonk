package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	ReconcilerBatchSize   = 500
	reconcilerGracePeriod = 15 * time.Minute

	// ReconcilerVerifyBatch bounds a sample because reading objects to verify
	// their hashes can incur S3 egress charges.
	ReconcilerVerifyBatch = 10

	// reconcilerFullPassInterval is how long scheduled runs wait after reading
	// or listing every object before they start again, because a store charges
	// for both.
	reconcilerFullPassInterval = 7 * 24 * time.Hour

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
		Description: "Checks storage for missing or damaged files",
		Schedule:    "0 */30 * * * *",
		Run:         worker.run,
	}
}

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

	// Last, so that a store that refuses to list does not stop the other checks.
	unknown, err := j.findUnknownObjects(ctx)
	return missing + stalled + mismatched + unknown, err
}

// skipFullPass reports whether a scheduled run comes too soon after the last
// full pass. A run that someone starts by hand never does.
func (j *reconciler) skipFullPass(ctx context.Context, name string, report func(float64)) (bool, error) {
	if ctx.Value(scheduledRun{}) == nil {
		return false, nil
	}
	findings, recent, err := j.store.RecentReconciliationFindings(ctx, name, time.Now().Add(-reconcilerFullPassInterval))
	if err != nil || !recent {
		return false, err
	}
	// The gauge starts at zero in a new process.
	report(float64(findings))
	return true, nil
}

// verifyChecksums reports mismatches. Overwriting either side would destroy
// evidence needed for recovery from a backup.
func (j *reconciler) verifyChecksums(ctx context.Context) (int, error) {
	const name = "checksum"
	if skip, err := j.skipFullPass(ctx, name, metrics.ReconcilerChecksumMismatches.Set); skip || err != nil {
		return 0, err
	}
	return j.scan(ctx, name, ReconcilerVerifyBatch,
		func(ctx context.Context, after repository.ReconciliationCursor, before time.Time, limit int) ([]repository.ReconciliationCandidate, error) {
			return j.store.ChecksumCandidates(ctx, after, before, reconcilerVerifyMaxBytes, limit)
		},
		j.checkChecksum, metrics.ReconcilerChecksumMismatches.Set,
	)
}

func (j *reconciler) checkChecksum(ctx context.Context, backend storage.Backend, c repository.ReconciliationCandidate) (bool, error) {
	reader, err := backend.Get(ctx, c.StorageKey)
	if err != nil {
		// Absent or unreachable is findMissingObjects' question, not this
		// one. Reporting it here too would double-count the same file.
		j.logger.Debug("could not read an object to verify it",
			"file_id", c.FileID, "project_id", c.ProjectID)
		return false, err
	}

	hasher := sha256.New()
	_, copyErr := io.Copy(hasher, reader)
	_ = reader.Close()
	if copyErr != nil {
		j.logger.Debug("could not finish reading an object to verify it",
			"file_id", c.FileID, "project_id", c.ProjectID)
		return false, copyErr
	}

	got := hex.EncodeToString(hasher.Sum(nil))
	if got == c.ChecksumSHA256 {
		return false, nil
	}

	j.logger.Error("stored bytes do not match the checksum recorded at upload",
		"file_id", c.FileID,
		"project_id", c.ProjectID,
	)
	return true, nil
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

func (j *reconciler) checkMissing(ctx context.Context, backend storage.Backend, ref repository.ReconciliationCandidate) (bool, error) {
	exists, err := backend.Exists(ctx, ref.StorageKey)
	if err != nil {
		// An unavailable store gives no evidence that the object is missing.
		j.logger.Debug("could not check object", "file_id", ref.FileID, "project_id", ref.ProjectID)
		return false, err
	}
	if exists {
		return false, nil
	}

	j.logger.Error("file row has no object in storage",
		"file_id", ref.FileID,
		"project_id", ref.ProjectID,
	)
	return true, nil
}

func (j *reconciler) scan(
	ctx context.Context,
	name string,
	batch int,
	fetch func(context.Context, repository.ReconciliationCursor, time.Time, int) ([]repository.ReconciliationCandidate, error),
	check func(context.Context, storage.Backend, repository.ReconciliationCandidate) (bool, error),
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
	hasUnread := false
	var unavailable map[model.StorageBackend]bool
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return findings, err
		}
		backend := j.storageManager.GetBackend(row.StorageBackend)
		if backend == nil {
			hasUnread = true
			if unavailable == nil {
				unavailable = make(map[model.StorageBackend]bool)
			}
			if !unavailable[row.StorageBackend] {
				j.logger.Warn("reconciliation skipped objects on an unregistered backend", "backend", row.StorageBackend, "scan", name)
				unavailable[row.StorageBackend] = true
			}
			continue
		}
		found, err := check(ctx, backend, row)
		if err != nil {
			hasUnread = true
		}
		if found {
			findings++
		}
	}

	var cursor repository.ReconciliationCursor
	if len(rows) == batch {
		cursor = rows[len(rows)-1].Position
	}
	total, err := j.store.SaveReconciliationCursor(ctx, name, cursor, findings, hasUnread)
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

// findUnknownObjects reports stored objects that the database does not know,
// for example after someone restored an older database. One pass lists
// everything, and a pass that fails starts from the beginning on the next run.
func (j *reconciler) findUnknownObjects(ctx context.Context) (int, error) {
	const name = "unknown_objects"
	if skip, err := j.skipFullPass(ctx, name, metrics.ReconcilerUnknownObjects.Set); skip || err != nil {
		return 0, err
	}

	before := time.Now().Add(-reconcilerGracePeriod)
	findings := 0
	for _, configured := range j.storageManager.Configured() {
		kind := model.StorageBackend(configured)
		backend := j.storageManager.GetBackend(kind)
		if backend == nil {
			continue
		}
		err := backend.List(ctx, func(objects []storage.Object) error {
			found, err := j.reportUnknown(ctx, kind, backend, objects, before)
			findings += found
			return err
		})
		if err != nil {
			return findings, fmt.Errorf("looking for unknown objects in %s storage: %w", kind, err)
		}
	}

	total, err := j.store.SaveReconciliationCursor(ctx, name, repository.ReconciliationCursor{}, findings, false)
	if err != nil {
		return findings, err
	}
	metrics.ReconcilerUnknownObjects.Set(float64(total))
	return findings, nil
}

func (j *reconciler) reportUnknown(ctx context.Context, kind model.StorageBackend, backend storage.Backend, objects []storage.Object, before time.Time) (int, error) {
	settled := make(map[string]storage.Object, len(objects))
	for _, object := range objects {
		if object.ModifiedAt.Before(before) {
			settled[object.Key] = object
		}
	}
	if len(settled) == 0 {
		return 0, nil
	}
	unknown, err := j.store.UnknownObjectKeys(ctx, kind, slices.Collect(maps.Keys(settled)))
	if err != nil {
		return 0, err
	}

	findings := 0
	for _, key := range unknown {
		// The object reaper may have removed the object and its row since the
		// store listed it.
		exists, err := backend.Exists(ctx, key)
		if err != nil {
			return findings, err
		}
		if !exists {
			continue
		}
		findings++
		j.logger.Warn("stored object is not in the database",
			"backend", kind,
			"storage_key", key,
			"size_bytes", settled[key].SizeBytes,
			"modified_at", settled[key].ModifiedAt,
		)
	}
	return findings, nil
}
