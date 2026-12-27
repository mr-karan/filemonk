package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	ObjectReaperBatchSize = 500
	reaperRunBudget       = time.Minute
)

// objectRetryBackoff is how long a failed deletion waits before being tried
// again. Long enough not to hammer a store that is down, short enough that a
// transient failure clears within an hour.
const objectRetryBackoff = 15 * time.Minute

// objectReaper is the only job that removes bytes from storage. Purging
// records the deletion in the transaction that removes the last reference, so
// queued work survives a process crash.
type objectReaper struct {
	deletions      *repository.ObjectDeletionRepository
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewObjectReaperJob(
	deletions *repository.ObjectDeletionRepository,
	storageManager *storage.Manager,
	logger *slog.Logger,
) Job {
	const id = "object_reaper"
	worker := objectReaper{
		deletions:      deletions,
		storageManager: storageManager,
		logger:         logger.With("job", id),
	}
	return Job{
		ID:          id,
		Description: "Frees storage from deleted files",
		Schedule:    "0 */5 * * * *",
		Run:         worker.run,
	}
}

func (j *objectReaper) run(ctx context.Context) (int, error) {
	cutoff := time.Now()
	deadline := cutoff.Add(reaperRunBudget)
	deleted, failed := 0, 0
	var lastErr error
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
			done, err := j.deleteObject(ctx, item)
			if err != nil {
				failed++
				lastErr = err
			}
			if done {
				deleted++
			}
		}

		if len(due) < ObjectReaperBatchSize {
			break
		}
		after = &due[len(due)-1]
	}

	if pending, err := j.deletions.Pending(ctx); err == nil {
		metrics.PendingObjectDeletions.Set(float64(pending))
	}

	if failed > 0 {
		return deleted, errors.Join(fmt.Errorf("%d objects could not be deleted, the last one with: %w", failed, lastErr), ctx.Err())
	}
	return deleted, ctx.Err()
}

func (j *objectReaper) deleteObject(ctx context.Context, item repository.PendingObjectDeletion) (bool, error) {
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
		return false, fmt.Errorf("the %s storage backend is not registered", item.Backend)
	}

	if err := backend.Delete(ctx, item.StorageKey); err != nil {
		j.logger.Error("failed to delete an unreferenced object",
			"storage_key", item.StorageKey,
			"backend", item.Backend,
			"attempts", item.Attempts+1,
			"error", err,
		)
		j.retryObject(ctx, item, err.Error())
		return false, err
	}

	if err := j.deletions.Done(ctx, item.ID); err != nil {
		// The object is gone but the row remains. The next pass deletes an
		// object that is already absent, which every backend treats as
		// success, so this self-heals.
		j.logger.Warn("deleted an object but could not clear its queue entry",
			"storage_key", item.StorageKey, "error", err)
		return false, nil
	}

	return true, nil
}

func (j *objectReaper) retryObject(ctx context.Context, item repository.PendingObjectDeletion, reason string) {
	if err := j.deletions.Failed(ctx, item.ID, reason, time.Now().Add(objectRetryBackoff)); err != nil {
		j.logger.Warn("failed to schedule object deletion retry", "storage_key", item.StorageKey, "error", err)
	}
}
