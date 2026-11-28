package e2e

import (
	"bytes"
	"context"
	"github.com/mr-karan/filemonk/internal/repository"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/jobs"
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
	corrupt := env.CreateFile(root, owner, "corrupt.txt", []byte("these bytes will be replaced"))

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
	replacement := []byte("something else entirely!!!!!!")
	if err := backend.Put(ctx, corrupt.StorageKey,
		bytes.NewReader(replacement), int64(len(replacement)), "text/plain"); err != nil {
		t.Fatalf("failed to plant the corruption: %v", err)
	}

	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError}))
	reconciler := jobs.NewReconcilerJob(repository.NewJobRepository(env.DB.Pool), env.StorageManager, logger)

	// The sample is small and random, so one pass may not reach the corrupt
	// file. Run until it has had a fair chance rather than asserting on a
	// single draw — with two candidate files and a batch of ten, this is
	// certain well inside the loop.
	found := false
	for i := 0; i < 20 && !found; i++ {
		if _, err := reconciler.Run(ctx); err != nil {
			t.Fatalf("the reconciler failed: %v", err)
		}
		found = strings.Contains(logs.String(), corrupt.ID.String())
	}

	if !found {
		t.Fatal("the reconciler never noticed that a file's bytes stopped matching its checksum")
	}

	// The healthy file must not be reported. A verifier that flags everything
	// is as useless as one that flags nothing.
	if strings.Contains(logs.String(), intact.ID.String()) {
		t.Errorf("an intact file was reported as corrupt:\n%s", logs.String())
	}

	stored, err := backend.Get(ctx, intact.StorageKey)
	if err != nil {
		t.Fatalf("failed to read the intact file: %v", err)
	}
	defer func() { _ = stored.Close() }()

	got, err := io.ReadAll(stored)
	if err != nil {
		t.Fatalf("failed to read the intact file's bytes: %v", err)
	}
	if string(got) != "these bytes are fine" {
		t.Errorf("the intact file's bytes changed: %q", got)
	}
}

// lockedBuffer collects log output the reconciler writes while it runs.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
