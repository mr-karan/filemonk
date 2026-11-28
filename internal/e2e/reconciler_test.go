package e2e

import (
	"log/slog"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestReconcilerDetectsDrift(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := t.Context()

	owner := env.CreateUser("reconcile@test.com", "Owner", true)
	project := env.CreateProject(owner, "Reconcile", "reconcile")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "intact.txt", []byte("all good"))
	if _, err := env.DB.Pool.Exec(ctx, `
		UPDATE files SET created_at = NOW() - INTERVAL '1 hour', content_created_at = NOW() - INTERVAL '1 hour'
		WHERE id = $1`, file.ID); err != nil {
		t.Fatalf("failed to backdate file: %v", err)
	}

	job := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, slog.New(slog.DiscardHandler))
	if found, err := job.Run(ctx); err != nil || found != 0 {
		t.Fatalf("healthy file produced %d findings, want 0 (err=%v)", found, err)
	}

	// Simulate restoring the objects from a backup older than the database.
	backend := env.StorageManager.GetDefaultBackend()
	if err := backend.Delete(ctx, file.StorageKey); err != nil {
		t.Fatalf("failed to remove object: %v", err)
	}
	if found, err := job.Run(ctx); err != nil || found != 1 {
		t.Errorf("missing object produced %d findings, want 1 (err=%v)", found, err)
	}
	if got, err := env.Tree.GetFile(ctx, file.ID); err != nil || got == nil {
		t.Errorf("file metadata should survive reconciliation of its missing object: file=%v err=%v", got, err)
	}
}
