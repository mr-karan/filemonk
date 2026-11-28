package e2e

import (
	"context"
	"log/slog"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestTrashReaperDrainsBeyondFailedEntries(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	owner := env.CreateUser("trash-backlog@test.com", "Owner", true)
	project := env.CreateProject(owner, "Trash backlog", "trash-backlog")
	root := env.GetRootFolder(project)

	settings := env.Settings.Get()
	settings.TrashRetentionDays = 30
	if err := env.Settings.Save(ctx, settings, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO files (folder_id, uploaded_by, name, storage_key, deleted_at)
		SELECT $1::uuid, $2::uuid, 'blocked-' || n, 'blocked-' || n, NOW() - INTERVAL '32 days'
		FROM generate_series(1, $3::integer) n
		UNION ALL
		SELECT $1::uuid, $2::uuid, 'healthy-' || n, 'healthy-' || n, NOW() - INTERVAL '31 days'
		FROM generate_series(1, $3::integer + 1) n`, root.ID, owner.ID, jobs.TTLReaperBatchSize); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		CREATE FUNCTION test_block_trash_purge() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected purge failure';
		END;
		$$;
		CREATE TRIGGER test_block_trash_purge BEFORE DELETE ON files FOR EACH ROW
		WHEN (OLD.name LIKE 'blocked-%') EXECUTE FUNCTION test_block_trash_purge()`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := env.DB.Pool.Exec(ctx, `
			DROP TRIGGER test_block_trash_purge ON files;
			DROP FUNCTION test_block_trash_purge()`); err != nil {
			t.Error(err)
		}
	}()

	logger := slog.New(slog.DiscardHandler)
	reaper := jobs.NewTTLReaperJob(env.DB.Pool, env.DB.Queries, env.TrashRepo, env.ObjectDeletionRepo, env.Settings, env.StorageManager, logger)
	got, err := reaper.Run(ctx)
	if want := jobs.TTLReaperBatchSize + 1; err != nil || got != want {
		t.Errorf("purged %d healthy trash entries, want %d (err=%v)", got, want, err)
	}
	var remaining int
	if err := env.DB.Pool.QueryRow(ctx, `SELECT count(*) FROM files WHERE folder_id = $1`, root.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != jobs.TTLReaperBatchSize {
		t.Errorf("%d trash entries remain, want only the %d entries that failed", remaining, jobs.TTLReaperBatchSize)
	}
}

func TestObjectReaperDrainsBeyondFailedEntries(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()

	if _, err := env.DB.Pool.Exec(ctx, `
		INSERT INTO pending_object_deletions (storage_key, storage_backend, delete_after)
		SELECT 'blocked-' || n, 'local', NOW() - INTERVAL '2 hours'
		FROM generate_series(1, $1::integer) n
		UNION ALL
		SELECT 'healthy-' || n, 'local', NOW() - INTERVAL '1 hour'
		FROM generate_series(1, $1::integer + 1) n`, jobs.ObjectReaperBatchSize); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(ctx, `
		CREATE FUNCTION test_block_object_retry() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failure to persist retry';
		END;
		$$;
		CREATE TRIGGER test_block_object_retry BEFORE UPDATE ON pending_object_deletions FOR EACH ROW
		WHEN (OLD.storage_key LIKE 'blocked-%') EXECUTE FUNCTION test_block_object_retry()`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := env.DB.Pool.Exec(ctx, `
			DROP TRIGGER test_block_object_retry ON pending_object_deletions;
			DROP FUNCTION test_block_object_retry()`); err != nil {
			t.Error(err)
		}
	}()

	backend := storage.NewFaultyBackend(env.StorageManager.GetDefaultBackend())
	backend.FailNext("Delete", jobs.ObjectReaperBatchSize)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)
	reaper := jobs.NewObjectReaperJob(env.ObjectDeletionRepo, env.StorageManager, slog.New(slog.DiscardHandler))

	got, err := reaper.Run(ctx)
	if want := jobs.ObjectReaperBatchSize + 1; err != nil || got != want {
		t.Errorf("cleared %d healthy deletion entries, want %d (err=%v)", got, want, err)
	}
	remaining, err := env.ObjectDeletionRepo.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if remaining != jobs.ObjectReaperBatchSize {
		t.Errorf("%d deletion entries remain, want only the %d entries that failed", remaining, jobs.ObjectReaperBatchSize)
	}
}
