package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestScheduledChecksumScanWaitsAfterAFullPass(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := t.Context()

	backend := storagetest.NewFaultyBackend(env.StorageManager.GetDefaultBackend())
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)

	const fileCount = 50
	owner := env.CreateUser("checksum-wait@test.com", "Owner", true)
	project := env.CreateProject(owner, "Checksum wait", "checksum-wait")
	root := env.GetRootFolder(project)
	var last *model.File
	for i := range fileCount {
		last = env.CreateFile(root, owner, fmt.Sprintf("%d.txt", i), []byte("original"))
	}
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET content_created_at = NOW() - INTERVAL '1 hour' WHERE folder_id = $1`, root.ID,
	); err != nil {
		t.Fatal(err)
	}

	store := repository.NewJobRepository(env.DB.Pool)
	logger := slog.New(slog.DiscardHandler)
	job := jobs.NewReconcilerJob(store, env.StorageManager, logger)
	scheduled, manual := runnerContexts(t, store, logger)

	// Time passes by moving the saved position into the past.
	advance := func(d time.Duration) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(ctx,
			`UPDATE reconciliation_cursors SET updated_at = updated_at - make_interval(secs => $1)`, d.Seconds(),
		); err != nil {
			t.Fatal(err)
		}
	}
	expectReads := func(ctx context.Context, what string, runs, want int) {
		t.Helper()
		before := backend.Calls("Get")
		for range runs {
			if _, err := job.Run(ctx); err != nil {
				t.Fatal(err)
			}
			advance(30 * time.Minute)
		}
		if got := backend.Calls("Get") - before; got != want {
			t.Errorf("%s: %d runs read %d objects, want %d", what, runs, got, want)
		}
	}

	const (
		week     = 7 * 24 * time.Hour
		fullPass = fileCount/jobs.ReconcilerVerifyBatch + 1
	)
	expectReads(scheduled, "one day of scheduled runs", 48, fileCount)
	expectReads(manual, "manual run during the wait", 1, jobs.ReconcilerVerifyBatch)
	expectReads(scheduled, "rest of the pass the manual run started", 48, fileCount-jobs.ReconcilerVerifyBatch)

	advance(week)
	backend.FailNext("Get", 1)
	expectReads(scheduled, "pass with a read error", fullPass, fileCount)
	if err := backend.Put(ctx, last.StorageKey, strings.NewReader("replaced"), 8, "text/plain"); err != nil {
		t.Fatal(err)
	}
	expectReads(scheduled, "pass right after a read error", fullPass, fileCount)

	metrics.ReconcilerChecksumMismatches.Set(0) // As in a new process.
	expectReads(scheduled, "wait after a finding", 1, 0)
	if got := metrics.ReconcilerChecksumMismatches.Get(); got != 1 {
		t.Errorf("checksum mismatch gauge after a restart = %v, want the saved 1", got)
	}
}

// runnerContexts returns the contexts that the runner gives a job for a
// scheduled run and for a manual one.
func runnerContexts(t *testing.T, store *repository.JobRepository, logger *slog.Logger) (scheduled, manual context.Context) {
	t.Helper()
	contexts := make(chan context.Context)
	probe := jobs.Job{ID: "context_probe", Schedule: "* * * * * *", Run: func(ctx context.Context) (int, error) {
		select {
		case contexts <- context.WithoutCancel(ctx):
		case <-ctx.Done():
		}
		return 0, nil
	}}

	receive := func(start func(*jobs.Runner)) context.Context {
		t.Helper()
		runner := jobs.NewRunner(store, logger, jobs.RunnerOptions{})
		defer runner.Stop()
		if err := runner.Register(probe); err != nil {
			t.Fatal(err)
		}
		start(runner)
		select {
		case ctx := <-contexts:
			return ctx
		case <-time.After(10 * time.Second):
			t.Fatal("the runner did not start the job")
			return nil
		}
	}

	scheduled = receive((*jobs.Runner).Start)
	manual = receive(func(runner *jobs.Runner) {
		if err := runner.RunNow(t.Context(), probe.ID); err != nil {
			t.Fatal(err)
		}
	})
	return scheduled, manual
}
