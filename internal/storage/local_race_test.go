package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
)

// TestPutSurvivesConcurrentPrune covers the interaction between deleting a file
// and writing a different one beside it.
//
// A delete removes the directories it leaves empty, and that walk can land
// between another writer's MkdirAll and its Create: the directory is empty at
// the moment it is inspected, so it goes, and the writer that just made it
// fails on a path it had every reason to expect. Nothing about the failure
// tells the caller it was spurious, so an upload dies for no reason the user
// could act on.
//
// An earlier version of this test wrote and deleted the *same* key, so a delete
// landing after the write removed the object and the test still passed — it
// only checked returned errors, never that the file survived. Both halves are
// asserted now: the writes succeed, and their contents are still there
// afterwards.
func TestPutSurvivesConcurrentPrune(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir(), "")
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()

	// Keeper and scratch share a directory. That is the whole point: deleting
	// the scratch file empties the directory, so the pruner removes it — while
	// the keeper is being written into that same directory. Putting them in
	// separate directories, as an earlier version of this test did, means the
	// prune never walks anywhere near the keeper and the race is never run.
	const rounds = 200

	keeper := func(i int) string { return fmt.Sprintf("project/dir-%d/keep.bin", i) }
	scratch := func(i int) string { return fmt.Sprintf("project/dir-%d/scratch.bin", i) }
	payload := func(i int) string { return fmt.Sprintf("payload-%d", i) }

	// Seed the scratch files so there is something to delete.
	for i := 0; i < rounds; i++ {
		if err := backend.Put(ctx, scratch(i), bytes.NewBufferString("scratch"), 7, "application/octet-stream"); err != nil {
			t.Fatalf("failed to seed %s: %v", scratch(i), err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, rounds*2)

	for i := 0; i < rounds; i++ {
		wg.Add(2)

		go func(i int) {
			defer wg.Done()
			body := payload(i)
			if err := backend.Put(ctx, keeper(i), bytes.NewBufferString(body), int64(len(body)), "application/octet-stream"); err != nil {
				errs <- fmt.Errorf("put %s: %w", keeper(i), err)
			}
		}(i)

		go func(i int) {
			defer wg.Done()
			if err := backend.Delete(ctx, scratch(i)); err != nil {
				errs <- fmt.Errorf("delete %s: %w", scratch(i), err)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent storage operation failed: %v", err)
	}

	// Every keeper must still be readable and hold exactly what was written.
	// A prune that removed a directory after its file landed would show up
	// here and nowhere else.
	for i := 0; i < rounds; i++ {
		r, err := backend.Get(ctx, keeper(i))
		if err != nil {
			t.Fatalf("keeper %s vanished: %v", keeper(i), err)
		}

		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatalf("failed to read %s: %v", keeper(i), err)
		}

		if string(got) != payload(i) {
			t.Errorf("%s = %q, want %q", keeper(i), got, payload(i))
		}
	}
}
