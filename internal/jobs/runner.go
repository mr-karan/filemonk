package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

var ErrJobNotFound = errors.New("job not found")

type Job struct {
	ID          string
	Description string
	Schedule    string
	Run         func(context.Context) (itemsProcessed int, err error)
}

type registeredJob struct {
	Job
	schedule cron.Schedule
}

type RunnerOptions struct {
	LeaseTTL           time.Duration
	LeaseRenewInterval time.Duration
}

var scheduleParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type Runner struct {
	store      *repository.JobRepository
	jobs       map[string]registeredJob
	cron       *cron.Cron
	logger     *slog.Logger
	mu         sync.RWMutex
	ctx        context.Context
	cancel     context.CancelFunc
	manualRuns sync.WaitGroup

	leaseTTL           time.Duration
	leaseRenewInterval time.Duration
}

func NewRunner(store *repository.JobRepository, logger *slog.Logger, opts RunnerOptions) *Runner {
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = jobLeaseTTL
	}
	if opts.LeaseRenewInterval == 0 {
		opts.LeaseRenewInterval = jobLeaseRenewInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Runner{
		store:              store,
		jobs:               make(map[string]registeredJob),
		cron:               cron.New(),
		logger:             logger,
		ctx:                ctx,
		cancel:             cancel,
		leaseTTL:           opts.LeaseTTL,
		leaseRenewInterval: opts.LeaseRenewInterval,
	}
}

func (r *Runner) Register(job Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.jobs[job.ID]; exists {
		return errors.New("job already registered: " + job.ID)
	}

	schedule, err := scheduleParser.Parse(job.Schedule)
	if err != nil {
		return fmt.Errorf("invalid schedule for %s: %w", job.ID, err)
	}
	if err := r.store.Register(r.ctx, job.ID, job.Description, job.Schedule); err != nil {
		return err
	}

	registered := registeredJob{Job: job, schedule: schedule}
	r.jobs[job.ID] = registered
	r.cron.Schedule(schedule, cron.FuncJob(func() { r.runJob(registered) }))
	r.logger.Info("registered job", "job", job.ID, "schedule", job.Schedule)
	return nil
}

func (r *Runner) Start() {
	r.cron.Start()
}

func (r *Runner) Stop() {
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()

	ctx := r.cron.Stop()
	<-ctx.Done()
	r.manualRuns.Wait()
}

// RunNow admits a manual run. Once admitted it belongs to the runner so a
// disconnect does not cancel the job, while shutdown still drains it.
func (r *Runner) RunNow(ctx context.Context, jobID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	job, exists := r.jobs[jobID]
	defer r.mu.RUnlock()

	if !exists {
		return fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
	}

	if err := r.ctx.Err(); err != nil {
		return err
	}

	r.manualRuns.Add(1)
	go func() {
		defer r.manualRuns.Done()
		r.runJob(job)
	}()
	return nil
}

func (r *Runner) runJob(job registeredJob) {
	// The job's own context, so losing the lease can stop the work rather than
	// merely being logged about. Two instances running the same job is the
	// state the lease exists to prevent; noticing it and carrying on regardless
	// prevents nothing.
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	logger := r.logger.With("job", job.ID)

	owner := uuid.New()
	acquired, tookOver, err := r.acquireLease(ctx, job.ID, owner)
	if err != nil {
		logger.Error("failed to lock job", "error", err)
		return
	}
	if !acquired {
		logger.Debug("job already running or disabled")
		return
	}
	if tookOver {
		logger.Warn("took over a job whose holder stopped reporting",
			"detail", "the previous run did not finish; its work may be partially done")
		metrics.JobLeaseTakeovers.WithLabelValues(job.ID).Inc()
	}

	// Keep the lease alive while the job runs, so a job that legitimately takes
	// longer than the lease is not stolen out from under itself.
	// Release on every exit. The status is also set to idle by the success and
	// failure updates below, but those leave lease_expires_at in the future —
	// which would block the next scheduled run for the rest of the lease.
	stopRenewals := r.renewLeaseUntilDone(ctx, job.ID, owner, logger, cancel)
	defer func() {
		stopRenewals()
		r.releaseLease(ctx, job.ID, owner, logger)
	}()

	runID := uuid.New()
	startTime := time.Now()

	if err := r.store.StartRun(ctx, runID, job.ID, startTime); err != nil {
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
	nextRun := job.schedule.Next(time.Now())

	metrics.JobDuration.WithLabelValues(job.ID).Update(duration.Seconds())

	var outcome *string
	if runErr != nil {
		errStr := runErr.Error()
		outcome = &errStr
		logger.Error("job failed", "error", runErr, "duration", duration, "items", itemsProcessed)
		metrics.JobExecutions.WithLabelValues(job.ID, "failure").Inc()
	} else {
		logger.Info("job completed", "duration", duration, "items", itemsProcessed)
		metrics.JobExecutions.WithLabelValues(job.ID, "success").Inc()
	}

	r.recordOutcome(reportCtx, job.ID, owner, outcome, &nextRun, logger)
	if err := r.store.FinishRun(reportCtx, runID, duration, itemsProcessed, outcome); err != nil {
		logger.Error("failed to finish job run", "error", err)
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
	recorded, err := r.store.RecordOutcome(ctx, jobID, owner, nextRun, runErr)

	if err != nil {
		logger.Error("failed to record job outcome", "error", err)
		return
	}
	if !recorded {
		logger.Warn("discarded the result of a run that no longer held its lease",
			"detail", "another instance owns this job; its result stands")
	}
}

// acquireLease can reclaim a job whose previous process died without clearing
// its running status.
func (r *Runner) acquireLease(ctx context.Context, jobID string, owner uuid.UUID) (acquired, tookOver bool, err error) {
	// RETURNING sees the row as it is *after* the update, where the status is
	// always 'running' and the lease always fresh — so the interesting value
	// has to be captured before the write. The subquery does that, and locks
	// the row so two schedulers cannot both read it as available.
	return r.store.AcquireLease(ctx, jobID, owner, r.leaseTTL)
}

// releaseLease hands the job back. Scoped to this owner so a run that was
// taken over after its lease lapsed cannot release the lease of whoever
// displaced it.
func (r *Runner) releaseLease(ctx context.Context, jobID string, owner uuid.UUID, logger *slog.Logger) {
	// A cancelled context is the shutdown path, which is exactly when the
	// lease most needs clearing; use a fresh one so the release still lands.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := r.store.ReleaseLease(releaseCtx, jobID, owner); err != nil {
		// Not fatal: the lease expires on its own. It just means the next run
		// waits for that instead of starting on schedule.
		logger.Warn("failed to release job lease", "error", err)
	}
}

func (r *Runner) renewLeaseUntilDone(ctx context.Context, jobID string, owner uuid.UUID, logger *slog.Logger, lost func()) func() {
	// Keep renewing during shutdown until the job and its reporting have finished.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})

	go func() {
		defer close(done)
		ticker := time.NewTicker(r.leaseRenewInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewed, err := r.store.RenewLease(ctx, jobID, owner, r.leaseTTL)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					// Not conclusive: the database being unreachable says
					// nothing about who owns the lease. Try again next tick.
					logger.Warn("failed to renew job lease", "error", err)
					continue
				}
				if !renewed {
					// The new lease owner already counted the takeover.
					// Counting it here would record the same event twice.
					logger.Warn("stopping: this job's lease was taken over while it was still running")
					lost()
					return
				}
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

func (r *Runner) ListJobs(ctx context.Context) ([]model.JobStatus, error) {
	list, err := r.store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].ScheduleHuman = describeCronSchedule(list[i].Schedule)
	}
	return list, nil
}

func (r *Runner) GetJob(ctx context.Context, jobID string) (*model.JobStatus, error) {
	job, err := r.store.GetJob(ctx, jobID)
	if err != nil || job == nil {
		return nil, err
	}
	job.ScheduleHuman = describeCronSchedule(job.Schedule)
	return job, nil
}

func describeCronSchedule(schedule string) string {
	parts := strings.Fields(schedule)
	if len(parts) != 6 || parts[0] != "0" || parts[3] != "*" || parts[4] != "*" || parts[5] != "*" {
		return schedule
	}

	minute, hour := parts[1], parts[2]
	if step, ok := strings.CutPrefix(minute, "*/"); ok && hour == "*" {
		if n, err := strconv.Atoi(step); err == nil && n > 0 && n < 60 {
			if n == 1 {
				return "Every minute"
			}
			return fmt.Sprintf("Every %d minutes", n)
		}
	}
	if minute == "0" {
		if hour == "*" || hour == "*/1" {
			return "Every hour"
		}
		if step, ok := strings.CutPrefix(hour, "*/"); ok {
			if n, err := strconv.Atoi(step); err == nil && n > 1 && n < 24 {
				return fmt.Sprintf("Every %d hours", n)
			}
		}
		if n, err := strconv.Atoi(hour); err == nil && n >= 0 && n < 24 {
			if n == 0 {
				return "Daily at midnight"
			}
			return fmt.Sprintf("Daily at %02d:00", n)
		}
	}
	return schedule
}
