package e2e

import (
	"context"
	"github.com/mr-karan/filemonk/internal/repository"
	"log/slog"
	"os"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestReconcilerDetectsDrift checks the job actually notices the two states
// that a crash between "bytes stored" and "row written" can leave behind.
//
// A reconciler that reports zero because it never looks is worse than none:
// it turns an unknown into a false assurance.
func TestReconcilerDetectsDrift(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	owner := env.CreateUser("reconcile@test.com", "Owner", true)
	project := env.CreateProject(owner, "Reconcile", "reconcile")
	root := env.GetRootFolder(project)

	job := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, logger)

	t.Run("a healthy instance reports nothing", func(t *testing.T) {
		env.CreateFile(root, owner, "intact.txt", []byte("all good"))

		found, err := job.Run(ctx)
		if err != nil {
			t.Fatalf("reconciler failed: %v", err)
		}
		if found != 0 {
			t.Errorf("found %d problems on a healthy instance, want 0", found)
		}
	})

	t.Run("a row whose object vanished is reported", func(t *testing.T) {
		file := env.CreateFile(root, owner, "vanished.txt", []byte("about to disappear"))

		// The object goes; the row stays. This is what a restore from an
		// older bucket snapshot looks like.
		backend := env.StorageManager.GetDefaultBackend()
		if err := backend.Delete(ctx, file.StorageKey); err != nil {
			t.Fatalf("failed to remove object: %v", err)
		}

		// Files are only checked once past the grace period, so backdate it.
		if _, err := env.DB.Pool.Exec(ctx,
			`UPDATE files SET created_at = NOW() - INTERVAL '1 hour', content_created_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, file.ID,
		); err != nil {
			t.Fatalf("failed to backdate file: %v", err)
		}

		found, err := job.Run(ctx)
		if err != nil {
			t.Fatalf("reconciler failed: %v", err)
		}
		if found < 1 {
			t.Error("reconciler did not notice a file with no object")
		}
	})

	t.Run("it reports rather than deletes", func(t *testing.T) {
		file := env.CreateFile(root, owner, "keepme.txt", []byte("must survive"))

		backend := env.StorageManager.GetDefaultBackend()
		if err := backend.Delete(ctx, file.StorageKey); err != nil {
			t.Fatalf("failed to remove object: %v", err)
		}
		if _, err := env.DB.Pool.Exec(ctx,
			`UPDATE files SET created_at = NOW() - INTERVAL '1 hour', content_created_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, file.ID,
		); err != nil {
			t.Fatalf("failed to backdate file: %v", err)
		}

		if _, err := job.Run(ctx); err != nil {
			t.Fatalf("reconciler failed: %v", err)
		}

		// The row must still be there. An object can be restored from backup;
		// a row the reconciler deleted cannot.
		got, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to read file: %v", err)
		}
		if got == nil {
			t.Error("reconciler deleted a row it should only have reported")
		}
	})

	t.Run("a recent file is not reported while it may still be settling", func(t *testing.T) {
		file := env.CreateFile(root, owner, "brandnew.txt", []byte("just written"))

		backend := env.StorageManager.GetDefaultBackend()
		if err := backend.Delete(ctx, file.StorageKey); err != nil {
			t.Fatalf("failed to remove object: %v", err)
		}

		// Left with its real creation time: inside the grace period, so it
		// must not be flagged. On an eventually-consistent store a HEAD can
		// briefly miss an object that exists.
		before, err := job.Run(ctx)
		if err != nil {
			t.Fatalf("reconciler failed: %v", err)
		}

		if _, err := env.DB.Pool.Exec(ctx,
			`UPDATE files SET created_at = NOW() - INTERVAL '1 hour', content_created_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, file.ID,
		); err != nil {
			t.Fatalf("failed to backdate file: %v", err)
		}

		after, err := job.Run(ctx)
		if err != nil {
			t.Fatalf("reconciler failed: %v", err)
		}

		if after <= before {
			t.Errorf("count did not rise once the file aged out of the grace period (%d then %d)", before, after)
		}
	})
}
