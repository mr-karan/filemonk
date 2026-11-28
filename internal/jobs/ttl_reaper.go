package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	TTLReaperJobID           = "ttl_reaper"
	TTLReaperBatchSize       = 100
	TTLReaperDefaultSchedule = "0 */15 * * * *"
)

type TTLReaperJob struct {
	pool           *pgxpool.Pool
	queries        *sqlc.Queries
	trashRepo      *repository.TrashRepository
	deletions      *repository.ObjectDeletionRepository
	settings       *service.SettingsService
	storageManager *storage.Manager
	logger         *slog.Logger
}

func NewTTLReaperJob(
	pool *pgxpool.Pool,
	queries *sqlc.Queries,
	trashRepo *repository.TrashRepository,
	deletions *repository.ObjectDeletionRepository,
	settings *service.SettingsService,
	storageManager *storage.Manager,
	logger *slog.Logger,
) *TTLReaperJob {
	return &TTLReaperJob{
		pool:           pool,
		queries:        queries,
		trashRepo:      trashRepo,
		deletions:      deletions,
		settings:       settings,
		storageManager: storageManager,
		logger:         logger.With("job", TTLReaperJobID),
	}
}

func (j *TTLReaperJob) ID() string {
	return TTLReaperJobID
}

func (j *TTLReaperJob) Description() string {
	return "Moves expired files to the trash and empties trash past its retention window"
}

func (j *TTLReaperJob) Schedule() string {
	return TTLReaperDefaultSchedule
}

func (j *TTLReaperJob) Run(ctx context.Context) (int, error) {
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
func (j *TTLReaperJob) purgeExpiredTrash(ctx context.Context) (int, error) {
	cfg := j.settings.Get()
	if cfg.TrashRetentionDays <= 0 {
		// Retention off: the trash is kept indefinitely, deliberately.
		return 0, nil
	}

	cutoff := time.Now().AddDate(0, 0, -cfg.TrashRetentionDays)

	ctx, cancel := context.WithTimeout(ctx, reaperRunBudget)
	defer cancel()

	purged := 0
	var after *repository.ExpiredTrashEntry
	for {
		entries, err := j.trashRepo.ListExpired(ctx, cutoff, after, TTLReaperBatchSize)
		if err != nil {
			return purged, err
		}

		for _, entry := range entries {
			if ctx.Err() != nil {
				return purged, ctx.Err()
			}

			keys, err := j.trashRepo.PurgeWithCleanup(
				ctx, entry.ProjectID, entry.ID, entry.Kind, model.StorageBackend(entry.Backend), j.deletions,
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
func (j *TTLReaperJob) processBatch(ctx context.Context) (int, error) {
	trashed, err := j.trashRepo.TrashExpired(ctx, TTLReaperBatchSize)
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

type TokenCleanupJob struct {
	queries *sqlc.Queries
	logger  *slog.Logger
}

func NewTokenCleanupJob(queries *sqlc.Queries, logger *slog.Logger) *TokenCleanupJob {
	return &TokenCleanupJob{
		queries: queries,
		logger:  logger.With("job", "token_cleanup"),
	}
}

func (j *TokenCleanupJob) ID() string {
	return "token_cleanup"
}

func (j *TokenCleanupJob) Description() string {
	return "Cleans up expired refresh tokens"
}

func (j *TokenCleanupJob) Schedule() string {
	return "0 0 * * * *"
}

func (j *TokenCleanupJob) Run(ctx context.Context) (int, error) {
	if err := j.queries.CleanupExpiredRefreshTokens(ctx); err != nil {
		return 0, fmt.Errorf("failed to cleanup refresh tokens: %w", err)
	}

	j.logger.Info("cleaned up expired tokens")
	return 0, nil
}

type JobRunCleanupJob struct {
	queries       *sqlc.Queries
	logger        *slog.Logger
	retentionDays int
}

func NewJobRunCleanupJob(queries *sqlc.Queries, logger *slog.Logger, retentionDays int) *JobRunCleanupJob {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	return &JobRunCleanupJob{
		queries:       queries,
		logger:        logger.With("job", "job_run_cleanup"),
		retentionDays: retentionDays,
	}
}

func (j *JobRunCleanupJob) ID() string {
	return "job_run_cleanup"
}

func (j *JobRunCleanupJob) Description() string {
	return "Cleans up old job run history"
}

func (j *JobRunCleanupJob) Schedule() string {
	return "0 0 3 * * *"
}

func (j *JobRunCleanupJob) Run(ctx context.Context) (int, error) {
	cutoff := time.Now().AddDate(0, 0, -j.retentionDays)
	cutoffPg := pgtype.Timestamptz{Time: cutoff, Valid: true}

	if err := j.queries.CleanupOldJobRuns(ctx, cutoffPg); err != nil {
		return 0, fmt.Errorf("failed to cleanup old job runs: %w", err)
	}

	j.logger.Info("cleaned up old job runs", "retention_days", j.retentionDays, "cutoff", cutoff)
	return 0, nil
}

func CreateDefaultJobs(
	pool *pgxpool.Pool,
	queries *sqlc.Queries,
	trashRepo *repository.TrashRepository,
	deletions *repository.ObjectDeletionRepository,
	settings *service.SettingsService,
	storageManager *storage.Manager,
	logger *slog.Logger,
) []Job {
	return []Job{
		NewTTLReaperJob(pool, queries, trashRepo, deletions, settings, storageManager, logger),
		NewObjectReaperJob(deletions, storageManager, logger),
		NewTokenCleanupJob(queries, logger),
		NewJobRunCleanupJob(queries, logger, 30),
		NewReconcilerJob(pool, storageManager, logger),
	}
}
