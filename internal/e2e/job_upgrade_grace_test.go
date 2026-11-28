package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestUpgradeDoesNotDuplicateARunningJob covers the moment the lease was
// introduced.
//
// The migration that added the lease columns had to do something about jobs
// already marked 'running', or an upgrade would inherit every job the old
// scheme had stuck. It cleared them to 'idle' with no lease — which, during a
// rolling upgrade, is a job an old instance may still be halfway through. The
// new instance sees an unclaimed job and starts a second copy of it: two TTL
// reapers over the same files, created by the very migration meant to make
// runs safe.
//
// A short unowned lease instead: nothing renews it, so a genuinely dead holder
// only delays the job by the grace period, and a live one gets the chance to
// finish.
func TestUpgradeDoesNotDuplicateARunningJob(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	job := &countingJob{id: "upgrade_job"}
	if err := env.JobRunner.Register(job.definition()); err != nil {
		t.Fatalf("failed to register job: %v", err)
	}

	// The row as the old scheme left it: running, with no lease because the
	// columns did not exist yet.
	if _, err := env.DB.Pool.Exec(ctx, `
		UPDATE background_jobs
		SET status = 'running', lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1`, job.id); err != nil {
		t.Fatalf("failed to set the pre-upgrade state: %v", err)
	}

	applyJobLeaseBackfill(t, ctx, env)

	// An instance that came up with the new code now tries to run it.
	if err := env.JobRunner.RunNow(ctx, job.id); err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if job.runs.Load() != 0 {
			t.Fatal("a job an old instance may still be running was started again by the " +
				"upgrade — for the TTL reaper that is two passes deleting the same files")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Once the grace period lapses with nobody renewing it, the job is fair
	// game again — otherwise the migration would strand it exactly as before.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE background_jobs SET lease_expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`,
		job.id); err != nil {
		t.Fatalf("failed to lapse the grace lease: %v", err)
	}

	if err := env.JobRunner.RunNow(ctx, job.id); err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for job.runs.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the job never ran again after its grace period expired")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// applyJobLeaseBackfill runs the data statements of the lease migration against
// the rows this test just set up. The migration itself has already been applied
// to the test database, so only its backfill is replayed — and it is read from
// the file rather than copied here, because a copy would keep passing after the
// migration changed.
func applyJobLeaseBackfill(t *testing.T, ctx context.Context, env *testutil.TestEnv) {
	t.Helper()

	sql, err := os.ReadFile("../database/migrations/000008_job_leases.up.sql")
	if err != nil {
		t.Fatalf("failed to read the migration: %v", err)
	}

	applied := 0
	for _, statement := range strings.Split(string(sql), ";") {
		if strings.TrimSpace(statement) == "" || strings.Contains(statement, "ALTER TABLE") {
			continue
		}
		if _, err := env.DB.Pool.Exec(ctx, statement); err != nil {
			t.Fatalf("failed to apply migration statement %q: %v", statement, err)
		}
		applied++
	}

	if applied == 0 {
		t.Fatal("the migration does nothing about jobs left running by the old scheme")
	}
}
