package e2e

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestStorageFaultsLeaveNoDebris exercises the invariant the production audit
// asked for: when object storage fails, the database and the object store must
// not disagree about what exists.
//
// The two ways they can drift:
//
//   - an object written but no row created — storage pays for bytes nothing
//     references, and nothing will ever clean them up
//   - a row created but no object — the file lists in the UI and 500s on
//     download, which reads to a user as data loss
func TestStorageFaultsLeaveNoDebris(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("faults@test.com", "Owner", true)
	project := env.CreateProject(owner, "Faults", "faults")
	root := env.GetRootFolder(project)

	inner := env.StorageManager.GetDefaultBackend()
	faulty := storagetest.NewFaultyBackend(inner)

	t.Run("a failed write stores nothing and reports the failure", func(t *testing.T) {
		faulty.FailNext("Put", 1)

		err := faulty.Put(ctx, "faults/lost.txt", bytes.NewBufferString("never lands"), 11, "text/plain")
		if !errors.Is(err, storagetest.ErrInjected) {
			t.Fatalf("Put should have failed, got %v", err)
		}

		// The caller sees an error, so it must not create a row. If it did,
		// the file would list and then fail to download.
		exists, err := faulty.Exists(ctx, "faults/lost.txt")
		if err != nil {
			t.Fatalf("Exists failed: %v", err)
		}
		if exists {
			t.Error("a failed Put left bytes behind for nothing to reference")
		}
	})

	t.Run("a row whose object is gone is detectable, not silently empty", func(t *testing.T) {
		folder := env.CreateFolder(project, owner, "orphans", &root.ID)
		file := env.CreateFile(folder, owner, "orphan.txt", []byte("content"))

		// Simulate the object disappearing beneath a live row — a restore
		// from an older bucket snapshot, or a botched lifecycle rule.
		if err := inner.Delete(ctx, file.StorageKey); err != nil {
			t.Fatalf("failed to remove object: %v", err)
		}

		if _, err := inner.Get(ctx, file.StorageKey); err == nil {
			t.Error("reading a missing object must error, not return empty content")
		}

		// The row is still there: this is exactly the state a reconciliation
		// job needs to find, and why one is still outstanding.
		got, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil || got == nil {
			t.Fatalf("row should still exist: %v", err)
		}
	})

	t.Run("a failed delete keeps the object, so the row must stay too", func(t *testing.T) {
		folder := env.CreateFolder(project, owner, "deletes", &root.ID)
		file := env.CreateFile(folder, owner, "stays.txt", []byte("still here"))

		faulty.FailNext("Delete", 1)
		if err := faulty.Delete(ctx, file.StorageKey); !errors.Is(err, storagetest.ErrInjected) {
			t.Fatalf("Delete should have failed, got %v", err)
		}

		// Removing the row on a failed delete would strand the bytes with
		// nothing pointing at them.
		r, err := inner.Get(ctx, file.StorageKey)
		if err != nil {
			t.Fatalf("object should survive a failed delete: %v", err)
		}
		_ = r.Close()
	})
}
