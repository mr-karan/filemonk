package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mr-karan/filemonk/internal/repository"
)

const (
	TTLReaperBatchSize = 100
)

type ttlReaper struct {
	tree          *repository.TreeStore
	retentionDays func() int
	logger        *slog.Logger
}

func NewTTLReaperJob(
	tree *repository.TreeStore,
	retentionDays func() int,
	logger *slog.Logger,
) Job {
	const id = "ttl_reaper"
	worker := ttlReaper{
		tree:          tree,
		retentionDays: retentionDays,
		logger:        logger.With("job", id),
	}
	return Job{
		ID:          id,
		Description: "Moves expired files to the trash and empties trash past its retention window",
		Schedule:    "0 */15 * * * *",
		Run:         worker.run,
	}
}

func (j *ttlReaper) run(ctx context.Context) (int, error) {
	totalDeleted := 0

	for {
		deleted, err := j.processBatch(ctx)
		if err != nil {
			return totalDeleted, err
		}

		totalDeleted += deleted

		if deleted < TTLReaperBatchSize {
			break
		}

		select {
		case <-ctx.Done():
			return totalDeleted, ctx.Err()
		default:
		}
	}

	purged, err := j.purgeExpiredTrash(ctx)
	totalDeleted += purged
	if err != nil {
		return totalDeleted, err
	}

	return totalDeleted, nil
}

// purgeExpiredTrash purges entries past retention and queues their objects for deletion.
func (j *ttlReaper) purgeExpiredTrash(ctx context.Context) (int, error) {
	days := j.retentionDays()
	if days <= 0 {
		// Retention off: the trash is kept indefinitely, deliberately.
		return 0, nil
	}

	now := time.Now()
	cutoff := now.AddDate(0, 0, -days)
	deadline := now.Add(reaperRunBudget)

	purged := 0
	var after *repository.ExpiredTrashEntry
	for time.Now().Before(deadline) && ctx.Err() == nil {
		entries, err := j.tree.ListExpired(ctx, cutoff, after, TTLReaperBatchSize)
		if err != nil {
			return purged, err
		}

		for _, entry := range entries {
			if !time.Now().Before(deadline) || ctx.Err() != nil {
				return purged, ctx.Err()
			}

			keys, err := j.tree.Purge(
				ctx, entry.ProjectID, entry.ID, entry.Kind,
			)
			if err != nil {
				// Another purge may have taken it first — the API offers the same
				// operation — which is not a failure of this pass.
				if errors.Is(err, repository.ErrTrashEntryNotFound) {
					continue
				}
				j.logger.Error("failed to purge expired trash entry",
					"kind", entry.Kind,
					"id", entry.ID,
					"project_id", entry.ProjectID,
					"error", err,
				)
				continue
			}

			purged++

			j.logger.Info("purged trash entry past retention",
				"kind", entry.Kind,
				"original_path", entry.OriginalPath,
				"deleted_at", entry.DeletedAt,
				"objects", len(keys),
			)
		}

		if len(entries) < TTLReaperBatchSize {
			break
		}
		// Advance past the last attempted entry even if its purge failed.
		after = entries[len(entries)-1]
	}

	return purged, ctx.Err()
}

// processBatch moves files past their TTL into the trash, where they stay recoverable.
func (j *ttlReaper) processBatch(ctx context.Context) (int, error) {
	trashed, err := j.tree.TrashExpired(ctx, TTLReaperBatchSize)
	if err != nil {
		return 0, err
	}

	if trashed > 0 {
		j.logger.Info("moved expired files to the trash",
			"count", trashed,
			"detail", "they are recoverable until the trash retention window passes",
		)
	}

	return trashed, nil
}

func NewTokenCleanupJob(tokens *repository.TokenRepository, logger *slog.Logger) Job {
	const id = "token_cleanup"
	logger = logger.With("job", id)
	return Job{
		ID:          id,
		Description: "Cleans up expired refresh tokens",
		Schedule:    "0 0 * * * *",
		Run: func(ctx context.Context) (int, error) {
			if err := tokens.CleanupExpired(ctx); err != nil {
				return 0, fmt.Errorf("failed to cleanup refresh tokens: %w", err)
			}
			logger.Info("cleaned up expired tokens")
			return 0, nil
		},
	}
}

const jobRunRetentionDays = 30

func NewJobRunCleanupJob(store *repository.JobRepository, logger *slog.Logger) Job {
	const id = "job_run_cleanup"
	logger = logger.With("job", id)
	return Job{
		ID:          id,
		Description: "Cleans up old job run history",
		Schedule:    "0 0 3 * * *",
		Run: func(ctx context.Context) (int, error) {
			cutoff := time.Now().AddDate(0, 0, -jobRunRetentionDays)
			if err := store.CleanOldRuns(ctx, cutoff); err != nil {
				return 0, fmt.Errorf("failed to cleanup old job runs: %w", err)
			}
			logger.Info("cleaned up old job runs", "retention_days", jobRunRetentionDays, "cutoff", cutoff)
			return 0, nil
		},
	}
}
