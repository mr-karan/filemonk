package e2e

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestReconcilerReportsUnknownObjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := t.Context()

	dir := t.TempDir()
	backend, err := storage.NewLocalBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)

	owner := env.CreateUser("unknown-objects@test.com", "Owner", true)
	project := env.CreateProject(owner, "Unknown objects", "unknown-objects")
	root := env.GetRootFolder(project)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	put := func(key string) string {
		t.Helper()
		if err := backend.Put(ctx, key, strings.NewReader("contents"), 8, "text/plain"); err != nil {
			t.Fatal(err)
		}
		return key
	}

	env.CreateFile(root, owner, "live.txt", []byte("live"))
	trashed := env.CreateFile(root, owner, "trashed.txt", []byte("trashed"))
	exec(`UPDATE files SET deleted_at = NOW() WHERE id = $1`, trashed.ID)
	exec(`INSERT INTO file_revisions (id, file_id, project_id, revision_number, name, storage_key, storage_backend,
	                                  size_bytes, mime_type, checksum_sha256, uploaded_by, created_at)
	      SELECT gen_random_uuid(), id, $2, 1, name, $3, 'local', 8, mime_type, '', uploaded_by, NOW()
	      FROM files WHERE id = $1`, trashed.ID, project.ID, put(storage.NewObjectKey(project.ID)))

	upload := uuid.New()
	exec(`INSERT INTO incomplete_uploads (id, project_id, folder_id, filename, size_bytes, storage_key, uploaded_by)
	      VALUES ($1, $2, $3, 'uploading.bin', 16, $4, $5)`,
		upload, project.ID, root.ID, put(storage.NewObjectKey(project.ID)), owner.ID)
	exec(`INSERT INTO upload_blocks (storage_key, upload_id, block_offset, size_bytes, storage_backend)
	      VALUES ($1, $2, 0, 8, 'local')`, put(storage.NewUploadBlockKey(upload)), upload)
	if err := env.ObjectDeletionRepo.Enqueue(ctx, model.StorageBackendLocal,
		[]string{put(storage.NewObjectKey(project.ID))}); err != nil {
		t.Fatal(err)
	}

	// Files that FileMonk did not write.
	put("backup/objects/notes.txt")
	put("lost+found/file")

	unknown := []string{
		put(storage.NewObjectKey(project.ID)),
		put(storage.NewObjectKey(uuid.New())),
		put(storage.NewUploadBlockKey(uuid.New())),
	}

	old := time.Now().Add(-time.Hour)
	if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	}); err != nil {
		t.Fatal(err)
	}
	recent := put(storage.NewObjectKey(project.ID))

	var logs bytes.Buffer
	job := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager,
		slog.New(slog.NewJSONHandler(&logs, nil)))
	if got, err := job.Run(ctx); err != nil || got != len(unknown) {
		t.Errorf("reconciler produced %d findings, want the %d unknown objects (err=%v)\n%s", got, len(unknown), err, logs.String())
	}
	for _, key := range unknown {
		if !strings.Contains(logs.String(), key) {
			t.Errorf("the log does not name the unknown object %s", key)
		}
		if exists, err := backend.Exists(ctx, key); err != nil || !exists {
			t.Errorf("unknown object %s: exists=%v err=%v, want it untouched", key, exists, err)
		}
	}
	if strings.Contains(logs.String(), recent) {
		t.Error("an object written a moment ago was reported")
	}
	if got := metrics.ReconcilerUnknownObjects.Get(); got != float64(len(unknown)) {
		t.Errorf("unknown object gauge = %v, want %d", got, len(unknown))
	}
}

func TestUnknownObjectScanWaitsAfterAFullPass(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := t.Context()

	dir := t.TempDir()
	local, err := storage.NewLocalBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	backend := storagetest.NewFaultyBackend(local)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, backend)

	key := storage.NewObjectKey(uuid.New())
	if err := local.Put(ctx, key, strings.NewReader("contents"), 8, "text/plain"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, key), old, old); err != nil {
		t.Fatal(err)
	}

	store := repository.NewJobRepository(env.DB.Pool)
	logger := slog.New(slog.DiscardHandler)
	job := jobs.NewReconcilerJob(store, env.StorageManager, logger)
	scheduled, manual := runnerContexts(t, store, logger)
	expect := func(ctx context.Context, what string, lists, findings int) {
		t.Helper()
		before := backend.Calls("List")
		got, err := job.Run(ctx)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if calls := backend.Calls("List") - before; calls != lists || got != findings {
			t.Errorf("%s listed the storage %d times and found %d, want %d and %d", what, calls, got, lists, findings)
		}
	}

	backend.FailNext("List", 1)
	if _, err := job.Run(scheduled); !errors.Is(err, storagetest.ErrInjected) {
		t.Errorf("run that could not list the storage returned %v, want the storage error", err)
	}
	expect(scheduled, "run after a failure", 1, 1)

	metrics.ReconcilerUnknownObjects.Set(0) // As in a new process.
	expect(scheduled, "run during the wait", 0, 0)
	if got := metrics.ReconcilerUnknownObjects.Get(); got != 1 {
		t.Errorf("unknown object gauge after a restart = %v, want the saved 1", got)
	}
	expect(manual, "manual run during the wait", 1, 1)

	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE reconciliation_cursors SET updated_at = updated_at - INTERVAL '7 days'`); err != nil {
		t.Fatal(err)
	}
	expect(scheduled, "run after 7 days", 1, 1)

	env.StorageManager.RegisterBackend(model.StorageBackendLocal, removedAfterListing{Backend: backend, key: key})
	expect(manual, "run during which the object was removed", 1, 0)
	if got := metrics.ReconcilerUnknownObjects.Get(); got != 0 {
		t.Errorf("unknown object gauge after the object is gone = %v, want 0", got)
	}
}

// removedAfterListing removes an object once it has been listed, as the object
// reaper can.
type removedAfterListing struct {
	storage.Backend
	key string
}

func (b removedAfterListing) List(ctx context.Context, fn func([]storage.Object) error) error {
	return b.Backend.List(ctx, func(objects []storage.Object) error {
		if err := b.Delete(ctx, b.key); err != nil {
			return err
		}
		return fn(objects)
	})
}
