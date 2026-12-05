package e2e

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// leaseSensitiveJob reports whether it was told to stop, and gives up on its
// own after a while so a run that is never told to stop fails the test instead
// of hanging it.
type leaseSensitiveJob struct {
	id        string
	started   chan struct{}
	once      sync.Once
	cancelled atomic.Bool
}

func (j *leaseSensitiveJob) definition() jobs.Job {
	return jobs.Job{ID: j.id, Description: "a job that watches its context", Schedule: "0 0 * * * *", Run: j.Run}
}

func (j *leaseSensitiveJob) Run(ctx context.Context) (int, error) {
	j.once.Do(func() { close(j.started) })

	select {
	case <-ctx.Done():
		j.cancelled.Store(true)
	case <-time.After(10 * time.Second):
	}
	return 7, nil
}

// TestARunThatLosesItsLeaseStopsAndCannotOverwriteTheWinner covers what happens
// after a lease lapses under a run that is still going.
//
// Renewal failures were logged and ignored: lose connectivity for longer than
// the TTL and another instance acquires the lapsed lease and starts the same
// job, and when the first instance comes back its renewal finds the lease gone
// — and the first run carries on anyway. Two live runs of the TTL reaper mean
// two passes deleting the same files. Worse, the superseded run then wrote its
// own result over the winner's: status back to idle under a live run, the run
// counter moved for work that was thrown away, and an error belonging to
// neither of them.
func TestARunThatLosesItsLeaseStopsAndCannotOverwriteTheWinner(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	// A lease clock short enough to watch. The production TTL is two minutes.
	jobRepo := repository.NewJobRepository(env.DB.Pool)
	runner := jobs.NewRunner(jobRepo, slog.New(slog.DiscardHandler), jobs.RunnerOptions{
		LeaseTTL: 2 * time.Second, LeaseRenewInterval: 100 * time.Millisecond,
	})
	defer runner.Stop()

	job := &leaseSensitiveJob{id: "lease_loss_job", started: make(chan struct{})}
	if err := runner.Register(job.definition()); err != nil {
		t.Fatalf("failed to register job: %v", err)
	}

	if err := runner.RunNow(ctx, job.id); err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}

	select {
	case <-job.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job never started")
	}

	// Another instance takes the job over, which is what it is entitled to do
	// once a lease has lapsed.
	thief := uuid.New()
	if _, err := env.DB.Pool.Exec(ctx, `
		UPDATE background_jobs
		SET status = 'running', lease_owner = $2, lease_expires_at = NOW() + INTERVAL '1 hour'
		WHERE id = $1`, job.id, thief); err != nil {
		t.Fatalf("failed to hand the lease to another instance: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for !job.cancelled.Load() {
		if time.Now().After(deadline) {
			// Not fatal, so the rest of the damage is reported too: a run that
			// will not stop still has its result to write.
			t.Error("the run kept going after its lease was taken over — " +
				"two instances are now doing the same job, which is the thing " +
				"the lease exists to prevent")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for the superseded run to finish reporting, then check what it was
	// allowed to write. Its own job_runs row is its to write; the job row is
	// not.
	deadline = time.Now().Add(15 * time.Second)
	for {
		runs, total, err := jobRepo.GetJobRuns(ctx, job.id, 1, 0)
		if err != nil {
			t.Fatalf("failed to read the run history: %v", err)
		}
		if total == 1 && len(runs) == 1 && runs[0].FinishedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the superseded run never recorded an outcome for itself")
		}
		time.Sleep(10 * time.Millisecond)
	}

	status, err := runner.GetJob(ctx, job.id)
	if err != nil || status == nil {
		t.Fatalf("failed to read the job: %v", err)
	}
	if status.Status != "running" || status.RunCount != 0 || status.LastRunAt != nil {
		t.Errorf("superseded run changed the job status: %+v", status)
	}

	runner.Stop()
	store := repository.NewJobRepository(env.DB.Pool)
	if stillHeld, err := store.RenewLease(ctx, job.id, thief, time.Minute); err != nil || !stillHeld {
		t.Errorf("the winning instance can no longer renew its lease: renewed=%v, err=%v", stillHeld, err)
	}
}
