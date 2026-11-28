package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	ObjectReaperJobID     = "object_reaper"
	ObjectReaperSchedule  = "0 */5 * * * *"
	ObjectReaperBatchSize = 500
	reaperRunBudget       = time.Minute
)

// objectRetryBackoff is how long a failed deletion waits before being tried
// again. Long enough not to hammer a store that is down, short enough that a
// transient failure clears within an hour.
const objectRetryBackoff = 15 * time.Minute

// ObjectReaperJob deletes objects whose grace period has passed.
//
// This is the only thing in the system that removes bytes from storage. Purging
// a file writes a queue row instead of calling the store, so the deletion is
// committed with the transaction that unreferenced it — a process that stops
// mid-flight loses neither the work nor the record of what it was doing, which
// is what the fire-and-forget goroutines it replaced used to do.
type ObjectReaperJob struct {
	deletions      *repository.ObjectDeletionRepository
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewObjectReaperJob(
	deletions *repository.ObjectDeletionRepository,
	storageManager *storage.Manager,
	logger *slog.Logger,
) *ObjectReaperJob {
	return &ObjectReaperJob{
		deletions:      deletions,
		storageManager: storageManager,
		logger:         logger.With("job", ObjectReaperJobID),
	}
}

func (j *ObjectReaperJob) ID() string { return ObjectReaperJobID }

func (j *ObjectReaperJob) Description() string {
	return "Removes storage objects whose deletion grace period has passed"
}

func (j *ObjectReaperJob) Schedule() string { return ObjectReaperSchedule }

func (j *ObjectReaperJob) Run(ctx context.Context) (int, error) {
	cutoff := time.Now()
	// Stop taking new work at the budget. An in-flight deletion still has to
	// record its result before the pass exits.
	deadline := cutoff.Add(reaperRunBudget)
	deleted := 0
	var after *repository.PendingObjectDeletion
drain:
	for time.Now().Before(deadline) && ctx.Err() == nil {
		due, err := j.deletions.Due(ctx, cutoff, after, ObjectReaperBatchSize)
		if err != nil {
			return deleted, err
		}

		for _, item := range due {
			if !time.Now().Before(deadline) || ctx.Err() != nil {
				break drain
			}
			if j.deleteObject(ctx, item) {
				deleted++
			}
		}

		if len(due) < ObjectReaperBatchSize {
			break
		}
		// A failed queue update can leave an attempted key at its original due time.
		after = &due[len(due)-1]
	}

	if pending, err := j.deletions.Pending(ctx); err == nil {
		metrics.PendingObjectDeletions.Set(float64(pending))
	}

	return deleted, ctx.Err()
}

func (j *ObjectReaperJob) deleteObject(ctx context.Context, item repository.PendingObjectDeletion) bool {
	backend := j.storageManager.GetBackend(item.Backend)
	if backend == nil {
		// Deliberately not falling back to the default backend: deleting
		// this key from the wrong store would report success while leaving
		// the real object in place forever.
		j.logger.Error("cannot delete an object: its backend is not registered",
			"storage_key", item.StorageKey,
			"backend", item.Backend,
		)
		j.retryObject(ctx, item, "backend not registered")
		return false
	}

	if err := backend.Delete(ctx, item.StorageKey); err != nil {
		j.logger.Error("failed to delete an unreferenced object",
			"storage_key", item.StorageKey,
			"backend", item.Backend,
			"attempts", item.Attempts+1,
			"error", err,
		)
		j.retryObject(ctx, item, err.Error())
		return false
	}

	if err := j.deletions.Done(ctx, item.ID); err != nil {
		// The object is gone but the row remains. The next pass deletes an
		// object that is already absent, which every backend treats as
		// success, so this self-heals.
		j.logger.Warn("deleted an object but could not clear its queue entry",
			"storage_key", item.StorageKey, "error", err)
		return false
	}

	return true
}

func (j *ObjectReaperJob) retryObject(ctx context.Context, item repository.PendingObjectDeletion, reason string) {
	if err := j.deletions.Failed(ctx, item.ID, reason, time.Now().Add(objectRetryBackoff)); err != nil {
		j.logger.Warn("failed to schedule object deletion retry", "storage_key", item.StorageKey, "error", err)
	}
}
