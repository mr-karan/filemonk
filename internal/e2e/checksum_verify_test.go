package e2e

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestReconcilerFindsCorruptedBytes covers the check that did not exist.
//
// Every upload path hashes what it receives and stores the digest on the file
// row. Nothing ever compared that digest to the object again — a comment in the
// S3 backend claimed the reconciler did, and the reconciler only checked that
// the object was present. A file whose bytes were wrong therefore looked
// identical to a healthy one at every layer.
//
// This is not hypothetical: the upload resume path could publish a file padded
// with zeros where its first chunks belonged, exactly the right length so every
// size check passed, carrying a checksum that described bytes the object no
// longer held.
func TestReconcilerFindsCorruptedBytes(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("verify@test.com", "Owner", true)
	project := env.CreateProject(owner, "Verify", "verify")
	root := env.GetRootFolder(project)

	intact := env.CreateFile(root, owner, "intact.txt", []byte("these bytes are fine"))
	corrupt := env.CreateFile(root, owner, "corrupt.txt", []byte("intended bytes"))

	// The reconciler skips anything written in the last fifteen minutes, since
	// a fresh upload may still be settling on an eventually-consistent store.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE files SET created_at = NOW() - INTERVAL '1 hour', content_created_at = NOW() - INTERVAL '1 hour' WHERE folder_id = $1`, root.ID,
	); err != nil {
		t.Fatalf("failed to age the files: %v", err)
	}

	backend := env.StorageManager.GetDefaultBackend()

	// Storage corruption, reproduced directly: the object's bytes change while
	// the row — including its checksum — stays exactly as it was.
	replacement := []byte("modified bytes")
	if err := backend.Put(ctx, corrupt.StorageKey,
		bytes.NewReader(replacement), int64(len(replacement)), "text/plain"); err != nil {
		t.Fatalf("failed to plant the corruption: %v", err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
	reconciler := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, logger)
	if got, err := reconciler.Run(ctx); err != nil || got != 1 {
		t.Fatalf("reconciler reported %d findings, want one checksum mismatch (err=%v)", got, err)
	}
	finding := findLog(t, logs.String(), "stored bytes do not match the checksum recorded at upload")
	if finding["file_id"] != corrupt.ID.String() {
		t.Errorf("reported file ID = %v, want %s", finding["file_id"], corrupt.ID)
	}

	for _, check := range []struct {
		key, want string
	}{
		{intact.StorageKey, "these bytes are fine"},
		{corrupt.StorageKey, "modified bytes"},
	} {
		stored, err := backend.Get(ctx, check.key)
		if err != nil {
			t.Fatalf("failed to read object %s: %v", check.key, err)
		}
		got, err := io.ReadAll(stored)
		_ = stored.Close()
		if err != nil {
			t.Fatalf("failed to read object %s: %v", check.key, err)
		}
		if string(got) != check.want {
			t.Errorf("object %s contains %q, want %q", check.key, got, check.want)
		}
	}
}
