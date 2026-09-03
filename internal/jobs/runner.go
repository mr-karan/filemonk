package jobs

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/robfig/cron/v3"
)

type Job interface {
	ID() string
	Description() string
	Schedule() string
	Run(ctx context.Context) (itemsProcessed int, err error)
}

type Runner struct {
	queries *sqlc.Queries
	// pool is used for the lease queries. They are written by hand rather than
	// generated because regenerating the sqlc output against the current
	// toolchain rewrites unrelated queries and changes nullability elsewhere —
	// churn this change has no way to verify.
	pool   *pgxpool.Pool
	jobs   map[string]Job
	cron   *cron.Cron
	logger *slog.Logger
	mu     sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc

	leaseTTL           time.Duration
	leaseRenewInterval time.Duration
}

func NewRunner(pool *pgxpool.Pool, queries *sqlc.Queries, logger *slog.Logger) *Runner {
	ctx, cancel := context.WithCancel(context.Background())
	return &Runner{
		pool:               pool,
		queries:            queries,
		jobs:               make(map[string]Job),
		cron:               cron.New(cron.WithSeconds()),
		logger:             logger,
		ctx:                ctx,
		cancel:             cancel,
		leaseTTL:           jobLeaseTTL,
		leaseRenewInterval: jobLeaseRenewInterval,
	}
}

// SetLeaseTimingForTest shrinks the lease clock so a test can watch a renewal
// happen, take a lease away from a live run, and see what the run does about
// it. Call it before any job starts.
//
// It exists because the alternative is a test that sleeps past a two-minute
// TTL, and the test that did not want to sleep instead waited 200ms — less
// than the renewal interval — so it passed whether renewal worked or not.
// Production never calls this.
func (r *Runner) SetLeaseTimingForTest(ttl, renewInterval time.Duration) {
	r.leaseTTL = ttl
	r.leaseRenewInterval = renewInterval
}

func (r *Runner) Register(job Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.jobs[job.ID()]; exists {
		return errors.New("job already registered: " + job.ID())
	}

	_, err := r.queries.UpsertJob(r.ctx, sqlc.UpsertJobParams{
		ID:          job.ID(),
		Description: job.Description(),
		Schedule:    job.Schedule(),
		Enabled:     true,
	})
	if err != nil {
		return err
	}

	r.jobs[job.ID()] = job
	return nil
}

func (r *Runner) Start() error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, job := range r.jobs {
		j := job
		_, err := r.cron.AddFunc(j.Schedule(), func() {
			r.runJob(j)
		})
		if err != nil {
			return err
		}
		r.logger.Info("scheduled job", "job", j.ID(), "schedule", j.Schedule())
	}

	r.cron.Start()
	return nil
}

func (r *Runner) Stop() {
	r.cancel()
	ctx := r.cron.Stop()
	<-ctx.Done()
}

func (r *Runner) RunNow(ctx context.Context, jobID string) error {
	r.mu.RLock()
	job, exists := r.jobs[jobID]
	r.mu.RUnlock()

	if !exists {
		return errors.New("job not found: " + jobID)
	}

	go r.runJob(job)
	return nil
}

func (r *Runner) runJob(job Job) {
	// The job's own context, so losing the lease can stop the work rather than
	// merely being logged about. Two instances running the same job is the
	// state the lease exists to prevent; noticing it and carrying on regardless
	// prevents nothing.
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	logger := r.logger.With("job", job.ID())

	owner := uuid.New()
	acquired, tookOver, err := r.acquireLease(ctx, job.ID(), owner)
	if err != nil {
		logger.Error("failed to lock job", "error", err)
		return
	}
	if !acquired {
		logger.Debug("job already running or disabled")
		return
	}
	if tookOver {
		// Worth saying out loud: the only way to find an expired lease on a
		// running job is for the instance that held it to have died mid-run.
		logger.Warn("took over a job whose holder stopped reporting",
			"detail", "the previous run did not finish; its work may be partially done")
		metrics.JobLeaseTakeovers.WithLabelValues(job.ID()).Inc()
	}

	// Keep the lease alive while the job runs, so a job that legitimately takes
	// longer than the lease is not stolen out from under itself.
	stopRenewals := r.renewLeaseUntilDone(ctx, job.ID(), owner, logger, cancel)
	defer stopRenewals()

	// Release on every exit. The status is also set to idle by the success and
	// failure updates below, but those leave lease_expires_at in the future —
	// which would block the next scheduled run for the rest of the lease.
	defer r.releaseLease(ctx, job.ID(), owner, logger)

	runID := uuid.New()
	startTime := time.Now()

	_, err = r.queries.CreateJobRun(ctx, sqlc.CreateJobRunParams{
		ID:        runID,
		JobID:     job.ID(),
		Status:    "running",
		StartedAt: database.TimeToTimestamptz(startTime),
	})
	if err != nil {
		logger.Error("failed to create job run", "error", err)
	}

	logger.Info("starting job")

	itemsProcessed, runErr := job.Run(ctx)

	// The outcome is recorded even when ctx is done — shutdown, or this run
	// having lost its lease — because a run that records nothing reads as a run
	// that never happened. What stops a superseded run from rewriting the
	// winner's result is the owner check inside these updates, not the context.
	reportCtx, cancelReport := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelReport()

	duration := time.Since(startTime)
	durationMs := duration.Milliseconds()
	itemsInt32 := int32(itemsProcessed)

	nextRun := r.calculateNextRun(job.Schedule())

	metrics.JobDuration.WithLabelValues(job.ID()).Update(duration.Seconds())

	if runErr != nil {
		errStr := runErr.Error()
		logger.Error("job failed", "error", runErr, "duration", duration, "items", itemsProcessed)
		metrics.JobExecutions.WithLabelValues(job.ID(), "failure").Inc()

		r.recordOutcome(reportCtx, job.ID(), owner, &errStr, nextRun, logger)

		_ = r.queries.UpdateJobRun(reportCtx, sqlc.UpdateJobRunParams{
			ID:             runID,
			Status:         "failed",
			FinishedAt:     database.TimeToTimestamptz(time.Now()),
			DurationMs:     &durationMs,
			ItemsProcessed: &itemsInt32,
			Error:          &errStr,
		})
	} else {
		logger.Info("job completed", "duration", duration, "items", itemsProcessed)
		metrics.JobExecutions.WithLabelValues(job.ID(), "success").Inc()

		r.recordOutcome(reportCtx, job.ID(), owner, nil, nextRun, logger)

		_ = r.queries.UpdateJobRun(reportCtx, sqlc.UpdateJobRunParams{
			ID:             runID,
			Status:         "success",
			FinishedAt:     database.TimeToTimestamptz(time.Now()),
			DurationMs:     &durationMs,
			ItemsProcessed: &itemsInt32,
		})
	}
}

// jobLeaseTTL bounds how long a job may be considered alive without saying so.
// The renewal interval is deliberately well inside it, so an ordinary slow run
// never lapses and only a dead process does.
const (
	jobLeaseTTL           = 2 * time.Minute
	jobLeaseRenewInterval = 30 * time.Second
)

// recordOutcome writes the run's result onto the job row, but only while this
// run still holds the lease.
//
// A run whose lease lapsed has already been replaced: another instance
// acquired the job and is running it now. Writing status, counters and
// next_run_at unconditionally let the superseded run overwrite the winner's
// result — resetting the status to idle under a live run, counting a run twice,
// and clearing or setting an error belonging to neither. The owner predicate
// makes the last writer the owner rather than whoever finished last.
func (r *Runner) recordOutcome(ctx context.Context, jobID string, owner uuid.UUID, runErr *string, nextRun *time.Time, logger *slog.Logger) {
	const success = `
		UPDATE background_jobs
		SET status = 'idle', last_run_at = NOW(), last_success_at = NOW(), last_error = NULL,
		    run_count = run_count + 1, next_run_at = $3, updated_at = NOW()
		WHERE id = $1 AND lease_owner = $2`

	const failure = `
		UPDATE background_jobs
		SET status = 'idle', last_run_at = NOW(), last_error = $4,
		    fail_count = fail_count + 1, next_run_at = $3, updated_at = NOW()
		WHERE id = $1 AND lease_owner = $2`

	var tag pgconn.CommandTag
	var err error
	if runErr == nil {
		tag, err = r.pool.Exec(ctx, success, jobID, owner, nextRun)
	} else {
		tag, err = r.pool.Exec(ctx, failure, jobID, owner, nextRun, *runErr)
	}

	if err != nil {
		logger.Error("failed to record job outcome", "error", err)
		return
	}
	if tag.RowsAffected() == 0 {
		logger.Warn("discarded the result of a run that no longer held its lease",
			"detail", "another instance owns this job; its result stands")
	}
}

// acquireLease claims the job, reporting whether the claim was a takeover of a
// lapsed one.
//
// The lock used to be taken on status alone: 'running' was set on entry and
// cleared on the success and failure paths, both of which need the process to
// still be alive. A server killed mid-job left the row reading 'running' with
// nobody running it, and since the lock was only ever taken from 'idle', that
// job never ran again — on any instance, with no error recorded and no metric
// moved. The two jobs this silently switched off were the TTL reaper and the
// storage reconciler, which are precisely the ones that keep storage bounded.
func (r *Runner) acquireLease(ctx context.Context, jobID string, owner uuid.UUID) (acquired, tookOver bool, err error) {
	// RETURNING sees the row as it is *after* the update, where the status is
	// always 'running' and the lease always fresh — so the interesting value
	// has to be captured before the write. The subquery does that, and locks
	// the row so two schedulers cannot both read it as available.
	const q = `
		UPDATE background_jobs b
		SET status = 'running',
		    lease_owner = $2,
		    lease_expires_at = NOW() + $3::interval,
		    updated_at = NOW()
		FROM (
			SELECT id, status AS prev_status
			FROM background_jobs
			WHERE id = $1
			FOR UPDATE
		) prev
		WHERE b.id = prev.id
		  AND b.enabled = TRUE
		  AND (b.lease_expires_at IS NULL OR b.lease_expires_at < NOW())
		RETURNING prev.prev_status = 'running' AS was_stuck`

	var wasStuck bool
	err = r.pool.QueryRow(ctx, q, jobID, owner, r.leaseTTL.String()).Scan(&wasStuck)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}

	return true, wasStuck, nil
}

// releaseLease hands the job back. Scoped to this owner so a run that was
// taken over after its lease lapsed cannot release the lease of whoever
// displaced it.
func (r *Runner) releaseLease(ctx context.Context, jobID string, owner uuid.UUID, logger *slog.Logger) {
	const q = `
		UPDATE background_jobs
		SET lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND lease_owner = $2`

	// A cancelled context is the shutdown path, which is exactly when the
	// lease most needs clearing; use a fresh one so the release still lands.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if _, err := r.pool.Exec(releaseCtx, q, jobID, owner); err != nil {
		// Not fatal: the lease expires on its own. It just means the next run
		// waits for that instead of starting on schedule.
		logger.Warn("failed to release job lease", "error", err)
	}
}

// renewLeaseUntilDone extends the lease periodically and returns a function
// that stops doing so. lost is called if the lease is found to be held by
// somebody else, which is the run's cue to stop.
func (r *Runner) renewLeaseUntilDone(ctx context.Context, jobID string, owner uuid.UUID, logger *slog.Logger, lost func()) func() {
	done := make(chan struct{})
	var once sync.Once

	go func() {
		ticker := time.NewTicker(r.leaseRenewInterval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				const q = `
					UPDATE background_jobs
					SET lease_expires_at = NOW() + $3::interval, updated_at = NOW()
					WHERE id = $1 AND lease_owner = $2`

				tag, err := r.pool.Exec(ctx, q, jobID, owner, r.leaseTTL.String())
				if err != nil {
					// Not conclusive: the database being unreachable says
					// nothing about who owns the lease. Try again next tick.
					logger.Warn("failed to renew job lease", "error", err)
					continue
				}
				if tag.RowsAffected() == 0 {
					// Conclusive: the row exists and this owner is not on it,
					// so another instance acquired the lapsed lease and is
					// running this job now. Carrying on regardless was two live
					// runs of the same job — for the TTL reaper, two passes
					// deleting the same files — with only a log line to say so.
					// Not counted as a takeover here: whoever acquired the lease
					// already counted it, and counting both ends of one event
					// doubles the metric.
					logger.Warn("stopping: this job's lease was taken over while it was still running")
					lost()
					return
				}
			}
		}
	}()

	return func() { once.Do(func() { close(done) }) }
}

func (r *Runner) calculateNextRun(schedule string) *time.Time {
	parser := cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	sched, err := parser.Parse(schedule)
	if err != nil {
		return nil
	}
	next := sched.Next(time.Now())
	return &next
}

// jobStatusToString safely extracts job status from interface{}.
// pgx can return enum values as string or []byte depending on driver version.
func jobStatusToString(v interface{}) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return "unknown"
	}
}

func (r *Runner) ListJobs(ctx context.Context) ([]JobStatus, error) {
	jobs, err := r.queries.ListJobs(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]JobStatus, len(jobs))
	for i, j := range jobs {
		result[i] = JobStatus{
			ID:            j.ID,
			Description:   j.Description,
			Schedule:      j.Schedule,
			Enabled:       j.Enabled,
			Status:        jobStatusToString(j.Status),
			LastRunAt:     database.TimestamptzToTimePtr(j.LastRunAt),
			LastSuccessAt: database.TimestamptzToTimePtr(j.LastSuccessAt),
			LastError:     j.LastError,
			NextRunAt:     database.TimestamptzToTimePtr(j.NextRunAt),
			RunCount:      int64(j.RunCount),
			FailCount:     int64(j.FailCount),
		}
	}
	return result, nil
}

func (r *Runner) GetJob(ctx context.Context, jobID string) (*JobStatus, error) {
	j, err := r.queries.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &JobStatus{
		ID:            j.ID,
		Description:   j.Description,
		Schedule:      j.Schedule,
		Enabled:       j.Enabled,
		Status:        jobStatusToString(j.Status),
		LastRunAt:     database.TimestamptzToTimePtr(j.LastRunAt),
		LastSuccessAt: database.TimestamptzToTimePtr(j.LastSuccessAt),
		LastError:     j.LastError,
		NextRunAt:     database.TimestamptzToTimePtr(j.NextRunAt),
		RunCount:      int64(j.RunCount),
		FailCount:     int64(j.FailCount),
	}, nil
}

func (r *Runner) SetJobEnabled(ctx context.Context, jobID string, enabled bool) error {
	return r.queries.SetJobEnabled(ctx, sqlc.SetJobEnabledParams{
		ID:      jobID,
		Enabled: enabled,
	})
}

func (r *Runner) GetJobRuns(ctx context.Context, jobID string, limit, offset int) ([]JobRun, int, error) {
	total, err := r.queries.CountJobRuns(ctx, jobID)
	if err != nil {
		return nil, 0, err
	}

	runs, err := r.queries.ListJobRuns(ctx, sqlc.ListJobRunsParams{
		JobID:  jobID,
		Limit:  int32(limit),
		Offset: int32(offset),
	})
	if err != nil {
		return nil, 0, err
	}

	result := make([]JobRun, len(runs))
	for i, r := range runs {
		result[i] = JobRun{
			ID:             r.ID,
			JobID:          r.JobID,
			Status:         r.Status,
			StartedAt:      database.TimestamptzToTimePtr(r.StartedAt),
			FinishedAt:     database.TimestamptzToTimePtr(r.FinishedAt),
			DurationMs:     r.DurationMs,
			ItemsProcessed: r.ItemsProcessed,
			Error:          r.Error,
			Log:            r.Log,
		}
	}
	return result, int(total), nil
}

type JobStatus struct {
	ID            string     `json:"id"`
	Description   string     `json:"description"`
	Schedule      string     `json:"schedule"`
	ScheduleHuman string     `json:"schedule_human"`
	Enabled       bool       `json:"enabled"`
	Status        string     `json:"status"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastError     *string    `json:"last_error,omitempty"`
	NextRunAt     *time.Time `json:"next_run_at,omitempty"`
	RunCount      int64      `json:"run_count"`
	FailCount     int64      `json:"fail_count"`
}

type JobRun struct {
	ID             uuid.UUID  `json:"id"`
	JobID          string     `json:"job_id"`
	Status         string     `json:"status"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	DurationMs     *int64     `json:"duration_ms,omitempty"`
	ItemsProcessed *int32     `json:"items_processed,omitempty"`
	Error          *string    `json:"error,omitempty"`
	Log            *string    `json:"log,omitempty"`
}

func DescribeCronSchedule(schedule string) string {
	parts := strings.Fields(schedule)
	if len(parts) != 6 {
		return schedule
	}

	sec, min, hour, _, _, _ := parts[0], parts[1], parts[2], parts[3], parts[4], parts[5]

	if sec == "0" && min == "0" && hour == "*" {
		return "Every hour"
	}
	if sec == "0" && min == "*/5" && hour == "*" {
		return "Every 5 minutes"
	}
	if sec == "0" && min == "*/15" && hour == "*" {
		return "Every 15 minutes"
	}
	if sec == "0" && min == "0" && hour == "0" {
		return "Daily at midnight"
	}
	if sec == "0" && min == "0" && hour == "*/6" {
		return "Every 6 hours"
	}

	return schedule
}
