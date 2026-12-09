package e2e

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type shutdownJob struct {
	started chan struct{}
	run     func(context.Context) (int, error)
}

func (j shutdownJob) definition() jobs.Job {
	return jobs.Job{ID: "shutdown_test_job", Description: "test job cleanup", Schedule: "0 0 * * * *", Run: j.Run}
}

func (j shutdownJob) Run(ctx context.Context) (int, error) {
	close(j.started)
	return j.run(ctx)
}

func TestJobRunnerStopWaitsForManualRun(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finish := make(chan struct{})
	closing := make(chan struct{})
	job := shutdownJob{started: make(chan struct{}), run: func(ctx context.Context) (int, error) {
		<-ctx.Done()
		close(closing)
		<-finish
		return 0, ctx.Err()
	}}
	if err := env.JobRunner.Register(job.definition()); err != nil {
		t.Fatal(err)
	}
	if err := env.JobRunner.RunNow(ctx, job.definition().ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.started:
	case <-ctx.Done():
		t.Fatal("manual run never started")
	}

	stopped := make(chan struct{})
	go func() {
		env.JobRunner.Stop()
		close(stopped)
	}()

	select {
	case <-closing:
	case <-ctx.Done():
		close(finish)
		t.Fatal("manual run was never canceled")
	}
	select {
	case <-stopped:
		t.Error("Stop returned while manual run cleanup was still blocked")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("Stop did not return after the manual run finished")
	}
	store := repository.NewJobRepository(env.DB.Pool)
	acquired, tookOver, err := store.AcquireLease(ctx, job.definition().ID, uuid.New(), time.Minute, false)
	if err != nil || !acquired || tookOver {
		t.Errorf("next runner could not acquire the released lease: acquired=%v, tookOver=%v, err=%v", acquired, tookOver, err)
	}
}

type leaseReleaseObserver struct {
	sqlc.DBTX
	started  chan struct{}
	renewed  chan struct{}
	released chan bool
	once     sync.Once
}

func (db *leaseReleaseObserver) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.HasPrefix(query, "-- name: RenewJobLease "):
		db.once.Do(func() { close(db.started) })
		<-ctx.Done()
		select {
		case <-db.renewed:
		default:
			close(db.renewed)
		}
		return pgconn.CommandTag{}, ctx.Err()
	case strings.HasPrefix(query, "-- name: ReleaseJobLease "):
		select {
		case <-db.renewed:
			db.released <- true
		default:
			db.released <- false
		}
	}
	return db.DBTX.Exec(ctx, query, args...)
}

func TestJobRunnerStopsRenewalBeforeReleasingLease(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := &leaseReleaseObserver{
		DBTX: env.DB.Pool, started: make(chan struct{}), renewed: make(chan struct{}), released: make(chan bool, 1),
	}
	runner := jobs.NewRunner(repository.NewJobRepository(db), slog.New(slog.DiscardHandler), jobs.RunnerOptions{
		LeaseTTL: time.Minute, LeaseRenewInterval: 10 * time.Millisecond,
	})
	defer runner.Stop()
	job := shutdownJob{started: make(chan struct{}), run: func(context.Context) (int, error) {
		select {
		case <-db.started:
		case <-ctx.Done():
		}
		return 0, ctx.Err()
	}}
	if err := runner.Register(job.definition()); err != nil {
		t.Fatal(err)
	}
	if err := runner.RunNow(ctx, job.definition().ID); err != nil {
		t.Fatal(err)
	}

	select {
	case stopped := <-db.released:
		if !stopped {
			t.Error("lease released while a renewal was still in flight")
		}
	case <-ctx.Done():
		t.Fatal("lease was not released")
	}
}
