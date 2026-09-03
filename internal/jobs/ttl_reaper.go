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

// purgeExpiredTrash destroys what has sat in the trash longer than the
// administrator's retention window.
//
// This is the one place in the system that destroys a user's bytes, so it says
// what it did rather than guessing. An object that
// cannot be deleted is logged with its key — the row is already gone and the
// key is the only remaining trace, so an unlogged failure here is storage
// nobody can ever account for. It is not retried and does not abort the pass:
// the rows are committed, and a storage outage must not stop the rest of the
// trash from being emptied.
func (j *TTLReaperJob) purgeExpiredTrash(ctx context.Context) (int, error) {
	cfg := j.settings.Get()
	if cfg.TrashRetentionDays <= 0 {
		// Retention off: the trash is kept indefinitely, deliberately.
		return 0, nil
	}

	cutoff := time.Now().AddDate(0, 0, -cfg.TrashRetentionDays)

	entries, err := j.trashRepo.ListExpired(ctx, cutoff, TTLReaperBatchSize)
	if err != nil {
		return 0, fmt.Errorf("failed to list expired trash: %w", err)
	}

	purged := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			return purged, ctx.Err()
		}

		keys, err := j.trashRepo.Purge(ctx, entry.ProjectID, entry.ID, entry.Kind)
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

		// Handed to the object reaper rather than deleted here. Deleting them
		// inline meant a purged folder of 10,000 files was minutes of round
		// trips inside this pass, and an object removed while a backup was
		// copying is missing from a backup whose dump still references it.
		if err := j.deletions.Enqueue(ctx, model.StorageBackend(entry.Backend), keys); err != nil {
			j.logger.Error("failed to queue object deletions for a purged trash entry",
				"kind", entry.Kind,
				"id", entry.ID,
				"objects", len(keys),
				"error", err,
			)
		}

		j.logger.Info("purged trash entry past retention",
			"kind", entry.Kind,
			"original_path", entry.OriginalPath,
			"deleted_at", entry.DeletedAt,
			"objects", len(keys),
		)
	}

	return purged, nil
}

// processBatch moves files past their TTL into the trash.
//
// This used to destroy the row and then the object, in a transaction followed
// by a fan-out of storage deletes — the two-phase shape that leaves debris when
// the second phase fails. It is now one UPDATE. Everything that actually
// destroys bytes lives in purgeExpiredTrash, which means there is exactly one
// of those in the system rather than two that had drifted apart.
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
	return "Cleans up expired refresh tokens and auth codes"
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
