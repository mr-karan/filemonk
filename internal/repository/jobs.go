package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type JobRepository struct {
	q *sqlc.Queries
}

func NewJobRepository(conn sqlc.DBTX) *JobRepository {
	return &JobRepository{q: sqlc.New(conn)}
}

func (r *JobRepository) Register(ctx context.Context, id, description, schedule string) error {
	if _, err := r.q.UpsertJob(ctx, sqlc.UpsertJobParams{ID: id, Description: description, Schedule: schedule, Enabled: true}); err != nil {
		return fmt.Errorf("registering job %s: %w", id, err)
	}
	return nil
}

func (r *JobRepository) StartRun(ctx context.Context, runID uuid.UUID, jobID string, at time.Time) error {
	_, err := r.q.CreateJobRun(ctx, sqlc.CreateJobRunParams{ID: runID, JobID: jobID, Status: "running", StartedAt: TimeToTimestamptz(at)})
	if err != nil {
		return fmt.Errorf("recording start of job %s: %w", jobID, err)
	}
	return nil
}

func (r *JobRepository) FinishRun(ctx context.Context, runID uuid.UUID, duration time.Duration, items int, runError *string) error {
	status := "success"
	if runError != nil {
		status = "failed"
	}
	durationMs, itemsProcessed := duration.Milliseconds(), int32(items)
	err := r.q.UpdateJobRun(ctx, sqlc.UpdateJobRunParams{
		ID: runID, Status: status, FinishedAt: TimeToTimestamptz(time.Now()),
		DurationMs: &durationMs, ItemsProcessed: &itemsProcessed, Error: runError,
	})
	if err != nil {
		return fmt.Errorf("recording result of job run %s: %w", runID, err)
	}
	return nil
}

func (r *JobRepository) RecordOutcome(ctx context.Context, id string, owner uuid.UUID, nextRun *time.Time, runError *string) (bool, error) {
	var rows int64
	var err error
	leaseOwner := UUIDToNullable(&owner)
	next := TimePtrToTimestamptz(nextRun)
	if runError == nil {
		rows, err = r.q.RecordJobSuccess(ctx, sqlc.RecordJobSuccessParams{JobID: id, LeaseOwner: leaseOwner, NextRunAt: next})
	} else {
		rows, err = r.q.RecordJobFailure(ctx, sqlc.RecordJobFailureParams{JobID: id, LeaseOwner: leaseOwner, NextRunAt: next, LastError: runError})
	}
	if err != nil {
		return false, fmt.Errorf("recording outcome of job %s: %w", id, err)
	}
	return rows != 0, nil
}

func (r *JobRepository) AcquireLease(ctx context.Context, id string, owner uuid.UUID, ttl time.Duration, requirePayload bool) (acquired, tookOver bool, err error) {
	tookOver, err = r.q.AcquireJobLease(ctx, sqlc.AcquireJobLeaseParams{
		JobID: id, RequirePayload: requirePayload, LeaseOwner: UUIDToNullable(&owner), LeaseTtl: pgtype.Interval{Microseconds: ttl.Microseconds(), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("acquiring job lease %s: %w", id, err)
	}
	return true, tookOver, nil
}

func (r *JobRepository) ReleaseLease(ctx context.Context, id string, owner uuid.UUID) error {
	if err := r.q.ReleaseJobLease(ctx, sqlc.ReleaseJobLeaseParams{ID: id, LeaseOwner: UUIDToNullable(&owner)}); err != nil {
		return fmt.Errorf("releasing job lease %s: %w", id, err)
	}
	return nil
}

func (r *JobRepository) RenewLease(ctx context.Context, id string, owner uuid.UUID, ttl time.Duration) (bool, error) {
	rows, err := r.q.RenewJobLease(ctx, sqlc.RenewJobLeaseParams{
		JobID: id, LeaseOwner: UUIDToNullable(&owner), LeaseTtl: pgtype.Interval{Microseconds: ttl.Microseconds(), Valid: true},
	})
	if err != nil {
		return false, fmt.Errorf("renewing job lease %s: %w", id, err)
	}
	return rows != 0, nil
}

func (r *JobRepository) ListJobs(ctx context.Context) ([]model.JobStatus, error) {
	rows, err := r.q.ListJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}
	result := make([]model.JobStatus, len(rows))
	for i, row := range rows {
		result[i] = jobToModel(row)
	}
	return result, nil
}

func (r *JobRepository) GetJob(ctx context.Context, id string) (*model.JobStatus, error) {
	row, err := r.q.GetJob(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting job %s: %w", id, err)
	}
	job := jobToModel(row)
	return &job, nil
}

func jobToModel(row sqlc.BackgroundJob) model.JobStatus {
	return model.JobStatus{
		ID: row.ID, Description: row.Description, Schedule: row.Schedule, Enabled: row.Enabled, Status: row.Status,
		LastRunAt: TimestamptzToTimePtr(row.LastRunAt), LastSuccessAt: TimestamptzToTimePtr(row.LastSuccessAt),
		LastError: row.LastError, NextRunAt: TimestamptzToTimePtr(row.NextRunAt), RunCount: int64(row.RunCount), FailCount: int64(row.FailCount),
	}
}

func (r *JobRepository) SetJobEnabled(ctx context.Context, id string, enabled bool) error {
	if err := r.q.SetJobEnabled(ctx, sqlc.SetJobEnabledParams{ID: id, Enabled: enabled}); err != nil {
		return fmt.Errorf("setting enabled state of job %s: %w", id, err)
	}
	return nil
}

func (r *JobRepository) GetJobRuns(ctx context.Context, jobID string, limit, offset int) ([]model.JobRun, int, error) {
	total, err := r.q.CountJobRuns(ctx, jobID)
	if err != nil {
		return nil, 0, fmt.Errorf("counting runs of job %s: %w", jobID, err)
	}
	rows, err := r.q.ListJobRuns(ctx, sqlc.ListJobRunsParams{JobID: jobID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, 0, fmt.Errorf("listing runs of job %s: %w", jobID, err)
	}
	result := make([]model.JobRun, len(rows))
	for i, row := range rows {
		result[i] = model.JobRun{
			ID: row.ID, JobID: row.JobID, Status: row.Status, StartedAt: TimestamptzToTimePtr(row.StartedAt),
			FinishedAt: TimestamptzToTimePtr(row.FinishedAt), DurationMs: row.DurationMs,
			ItemsProcessed: row.ItemsProcessed, Error: row.Error, Log: row.Log,
		}
	}
	return result, int(total), nil
}

func (r *JobRepository) CleanOldRuns(ctx context.Context, cutoff time.Time) error {
	if err := r.q.CleanupOldJobRuns(ctx, TimeToTimestamptz(cutoff)); err != nil {
		return fmt.Errorf("cleaning up job runs: %w", err)
	}
	return nil
}

type ReconciliationCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

func (r *JobRepository) ReconciliationCursor(ctx context.Context, name string) (ReconciliationCursor, error) {
	row, err := r.q.GetReconciliationCursor(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReconciliationCursor{}, nil
	}
	if err != nil {
		return ReconciliationCursor{}, fmt.Errorf("loading reconciliation cursor %q: %w", name, err)
	}
	return ReconciliationCursor{CreatedAt: TimestamptzToTime(row.LastCreatedAt), ID: uuid.UUID(row.LastID.Bytes)}, nil
}

// RecentReconciliationFindings returns the findings of a pass that finished
// after since and read every object. It reports false if there is no such pass
// or a new one has started.
func (r *JobRepository) RecentReconciliationFindings(ctx context.Context, name string, since time.Time) (int64, bool, error) {
	findings, err := r.q.GetRecentReconciliationFindings(ctx, sqlc.GetRecentReconciliationFindingsParams{Name: name, Since: since})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("loading reconciliation findings %q: %w", name, err)
	}
	return findings, true, nil
}

func (r *JobRepository) SaveReconciliationCursor(ctx context.Context, name string, cursor ReconciliationCursor, findings int, hasUnread bool) (int64, error) {
	count, err := r.q.SaveReconciliationCursor(ctx, sqlc.SaveReconciliationCursorParams{
		Name: name, LastCreatedAt: TimeToTimestamptz(cursor.CreatedAt),
		LastID: pgtype.UUID{Bytes: cursor.ID, Valid: !cursor.CreatedAt.IsZero()}, Findings: int64(findings), HasUnread: hasUnread,
	})
	if err != nil {
		return 0, fmt.Errorf("saving reconciliation cursor %q: %w", name, err)
	}
	return count, nil
}

type ReconciliationCandidate struct {
	Position       ReconciliationCursor
	FileID         uuid.UUID
	ProjectID      uuid.UUID
	StorageKey     string
	StorageBackend model.StorageBackend
	ChecksumSHA256 string
}

func (r *JobRepository) ChecksumCandidates(ctx context.Context, after ReconciliationCursor, before time.Time, maxSize int64, limit int) ([]ReconciliationCandidate, error) {
	rows, err := r.q.ListFilesForChecksumReconciliation(ctx, sqlc.ListFilesForChecksumReconciliationParams{
		LastCreatedAt: TimeToTimestamptz(after.CreatedAt), LastID: pgtype.UUID{Bytes: after.ID, Valid: after.ID != uuid.Nil},
		Before: before, MaxSize: maxSize, BatchSize: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("listing files for checksum verification: %w", err)
	}
	candidates := make([]ReconciliationCandidate, len(rows))
	for i, row := range rows {
		candidates[i] = ReconciliationCandidate{
			Position: ReconciliationCursor{CreatedAt: row.CreatedAt, ID: row.ID}, FileID: row.FileID, ProjectID: row.ProjectID,
			StorageKey: row.StorageKey, StorageBackend: model.StorageBackend(row.StorageBackend), ChecksumSHA256: row.ChecksumSha256,
		}
	}
	return candidates, nil
}

func (r *JobRepository) MissingObjectCandidates(ctx context.Context, after ReconciliationCursor, before time.Time, limit int) ([]ReconciliationCandidate, error) {
	rows, err := r.q.ListFilesForMissingObjectReconciliation(ctx, sqlc.ListFilesForMissingObjectReconciliationParams{
		LastCreatedAt: TimeToTimestamptz(after.CreatedAt), LastID: pgtype.UUID{Bytes: after.ID, Valid: after.ID != uuid.Nil},
		Before: before, BatchSize: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("listing files for missing object reconciliation: %w", err)
	}
	candidates := make([]ReconciliationCandidate, len(rows))
	for i, row := range rows {
		candidates[i] = ReconciliationCandidate{
			Position: ReconciliationCursor{CreatedAt: row.CreatedAt, ID: row.ID}, FileID: row.FileID, ProjectID: row.ProjectID,
			StorageKey: row.StorageKey, StorageBackend: model.StorageBackend(row.StorageBackend),
		}
	}
	return candidates, nil
}

// UnknownObjectKeys returns the keys that no file, version, upload, or queued
// deletion refers to.
func (r *JobRepository) UnknownObjectKeys(ctx context.Context, backend model.StorageBackend, keys []string) ([]string, error) {
	unknown, err := r.q.ListUnknownObjectKeys(ctx, sqlc.ListUnknownObjectKeysParams{
		StorageKeys: keys, StorageBackend: string(backend),
	})
	if err != nil {
		return nil, fmt.Errorf("looking up stored objects: %w", err)
	}
	return unknown, nil
}

func (r *JobRepository) CountStalledUploads(ctx context.Context, stalledBefore, finalizingBefore time.Time) (stalled, finalizing int64, err error) {
	counts, err := r.q.CountStalledUploads(ctx, sqlc.CountStalledUploadsParams{
		StalledBefore: TimeToTimestamptz(stalledBefore), FinalizingBefore: TimeToTimestamptz(finalizingBefore),
	})
	if err != nil {
		return 0, 0, fmt.Errorf("counting stalled uploads: %w", err)
	}
	return counts.Stalled, counts.Finalizing, nil
}
