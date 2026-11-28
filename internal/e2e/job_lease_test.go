package e2e

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// countingJob is a job whose only purpose is to report that it ran.
type countingJob struct {
	id    string
	runs  atomic.Int32
	block chan struct{}
}

func (j *countingJob) definition() jobs.Job {
	return jobs.Job{ID: j.id, Description: "test job", Schedule: "0 0 * * * *", Run: j.Run}
}

func (j *countingJob) Run(ctx context.Context) (int, error) {
	j.runs.Add(1)
	if j.block != nil {
		select {
		case <-j.block:
		case <-ctx.Done():
		}
	}
	return 1, nil
}

// TestJobLeaseSurvivesADeadInstance covers a job that could switch itself off
// permanently and say nothing.
//
// Locking a job set status = 'running', and the only paths that cleared it were
// the success and failure branches — both of which need the process to still be
// alive. A server killed mid-job (OOM, SIGKILL, an evicted node) left the row
// reading 'running' with nobody running it, and the lock was only ever taken
// from 'idle'. That job then never ran again, on any instance, with no error
// recorded and no metric moved.
//
// The two jobs this silently switched off are the TTL reaper and the storage
// reconciler: the ones that keep storage from growing without bound. The
// failure is invisible precisely where it is most expensive.
//
// Everything here goes through the real Runner. Asserting on hand-written SQL
// would prove only that Postgres works.
func TestJobLeaseSurvivesADeadInstance(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	job := &countingJob{id: "lease_test_job"}
	if err := env.JobRunner.Register(job.definition()); err != nil {
		t.Fatalf("failed to register job: %v", err)
	}

	runOnce := func(t *testing.T) {
		t.Helper()

		before := job.runs.Load()
		if err := env.JobRunner.RunNow(ctx, job.id); err != nil {
			t.Fatalf("RunNow failed: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for job.runs.Load() == before {
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("an ordinary run works and gives the lease back", func(t *testing.T) {
		runOnce(t)

		if job.runs.Load() != 1 {
			t.Fatalf("job ran %d times, want 1", job.runs.Load())
		}

		// The run counter is incremented inside Run, which returns before the
		// deferred release has run — so this has to wait for the release rather
		// than sample it once.
		var owner, expires *string
		deadline := time.Now().Add(5 * time.Second)
		for {
			if err := env.DB.Pool.QueryRow(ctx,
				`SELECT lease_owner::text, lease_expires_at::text FROM background_jobs WHERE id = $1`,
				job.id,
			).Scan(&owner, &expires); err != nil {
				t.Fatalf("failed to read job: %v", err)
			}
			if owner == nil && expires == nil {
				break
			}
			if time.Now().After(deadline) {
				// A finished run that keeps its lease blocks the next scheduled
				// one for as long as the lease lasts.
				t.Errorf("a finished job still holds its lease (owner=%v expires=%v)", owner, expires)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("a job abandoned by a dead instance runs again", func(t *testing.T) {
		// Exactly what a SIGKILL mid-run leaves behind: marked running, a lease
		// that has since lapsed, and nobody renewing it.
		if _, err := env.DB.Pool.Exec(ctx, `
			UPDATE background_jobs
			SET status = 'running',
			    lease_owner = gen_random_uuid(),
			    lease_expires_at = NOW() - INTERVAL '10 minutes'
			WHERE id = $1`, job.id); err != nil {
			t.Fatalf("failed to simulate a dead holder: %v", err)
		}

		before := job.runs.Load()
		runOnce(t)

		if job.runs.Load() == before {
			t.Error("a job abandoned by a dead instance never ran again — " +
				"the reaper and reconciler switch themselves off this way")
		}
	})

	t.Run("a live holder is not displaced", func(t *testing.T) {
		if _, err := env.DB.Pool.Exec(ctx, `
			UPDATE background_jobs
			SET status = 'running',
			    lease_owner = gen_random_uuid(),
			    lease_expires_at = NOW() + INTERVAL '2 minutes'
			WHERE id = $1`, job.id); err != nil {
			t.Fatalf("failed to set a live lease: %v", err)
		}

		before := job.runs.Load()
		runOnce(t)

		if job.runs.Load() != before {
			t.Error("a second instance ran a job that was already running")
		}

		// Leave it releasable for anything that follows.
		if _, err := env.DB.Pool.Exec(ctx,
			`UPDATE background_jobs SET lease_owner = NULL, lease_expires_at = NULL WHERE id = $1`,
			job.id); err != nil {
			t.Fatalf("failed to clear lease: %v", err)
		}
	})
}

// TestJobLeaseIsHeldWhileRunning checks the other half: a job that is genuinely
// still working must not be taken over just because it is slow.
//
// A lease that expires during normal work would let two instances run the same
// job concurrently — for the TTL reaper that means two passes deleting the same
// files, which is where "already deleted" errors and double-counted metrics
// come from.
//
// The lease clock is shortened so the run outlives several TTLs and the test
// can see the expiry move. It used to check the lease once, 200ms in — less
// than the renewal interval and far less than the TTL — so it would have passed
// with renewal ripped out entirely.
func TestJobLeaseIsHeldWhileRunning(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	const (
		leaseTTL      = 600 * time.Millisecond
		renewInterval = 100 * time.Millisecond
	)
	runner := jobs.NewRunner(repository.NewJobRepository(env.DB.Pool), slog.New(slog.DiscardHandler), jobs.RunnerOptions{
		LeaseTTL: leaseTTL, LeaseRenewInterval: renewInterval,
	})
	defer runner.Stop()

	job := &countingJob{id: "slow_test_job", block: make(chan struct{})}
	if err := runner.Register(job.definition()); err != nil {
		t.Fatalf("failed to register job: %v", err)
	}

	if err := runner.RunNow(ctx, job.id); err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}

	// Wait for it to be genuinely in flight.
	deadline := time.Now().Add(5 * time.Second)
	for job.runs.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	readLease := func() *time.Time {
		t.Helper()
		var expires *time.Time
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT lease_expires_at FROM background_jobs WHERE id = $1`, job.id,
		).Scan(&expires); err != nil {
			t.Fatalf("failed to read lease: %v", err)
		}
		return expires
	}

	first := readLease()
	if first == nil {
		t.Fatal("a running job holds no lease, so a second instance would run it too")
	}

	// Past the point where the original claim would have lapsed.
	time.Sleep(3 * leaseTTL)

	second := readLease()
	if second == nil {
		t.Fatal("the job gave up its lease while still running")
	}
	if !second.After(*first) {
		t.Errorf("lease expiry has not moved since %v: nothing is renewing it, so the job "+
			"is only safe from a takeover for as long as its first claim lasted", first)
	}
	if !second.After(time.Now()) {
		t.Errorf("lease expired at %v while the job is still running", second)
	}

	// A second attempt must find it held.
	before := job.runs.Load()
	if err := runner.RunNow(ctx, job.id); err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	if job.runs.Load() != before {
		t.Error("a running job was started a second time concurrently")
	}

	close(job.block)
}
