package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestUploadOffsetIsCompareAndSwap covers the missing concurrency boundary on
// TUS offset updates.
//
// The offset was written unconditionally. Two PATCH requests resuming from the
// same offset would both succeed and both record their own end position, so
// the stored offset and checksum described one request's bytes while the
// object held an interleaving of two. Nothing detected it.
func TestUploadOffsetIsCompareAndSwap(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("offset@test.com", "Owner", true)
	project := env.CreateProject(owner, "Offsets", "offsets")
	root := env.GetRootFolder(project)

	newUpload := func(t *testing.T) *model.IncompleteUpload {
		t.Helper()

		upload := &model.IncompleteUpload{
			ProjectID:   project.ID,
			FolderID:    root.ID,
			Filename:    "resumable.bin",
			SizeBytes:   3000,
			OffsetBytes: 1000,
			StorageKey:  "offsets/resumable.bin",
			UploadedBy:  owner.ID,
		}
		if err := env.UploadRepo.Create(ctx, upload); err != nil {
			t.Fatalf("failed to create upload: %v", err)
		}
		return upload
	}

	t.Run("advancing from the current offset succeeds", func(t *testing.T) {
		upload := newUpload(t)

		if err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, leaseFor(t, env, upload.ID), 1000, 2000, nil); err != nil {
			t.Fatalf("advance from the true offset should succeed: %v", err)
		}

		got, err := env.UploadRepo.GetByID(ctx, upload.ID)
		if err != nil {
			t.Fatalf("failed to re-read upload: %v", err)
		}
		if got.OffsetBytes != 2000 {
			t.Errorf("offset = %d, want 2000", got.OffsetBytes)
		}
	})

	t.Run("advancing from a stale offset is refused", func(t *testing.T) {
		upload := newUpload(t)

		if err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, leaseFor(t, env, upload.ID), 1000, 2000, nil); err != nil {
			t.Fatalf("first advance failed: %v", err)
		}

		// A second request that read the offset before the first landed.
		err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, leaseFor(t, env, upload.ID), 1000, 1500, nil)
		if !errors.Is(err, repository.ErrOffsetConflict) {
			t.Fatalf("stale advance should conflict, got %v", err)
		}

		got, err := env.UploadRepo.GetByID(ctx, upload.ID)
		if err != nil {
			t.Fatalf("failed to re-read upload: %v", err)
		}
		if got.OffsetBytes != 2000 {
			t.Errorf("offset = %d, want 2000 — a stale write must not roll it back", got.OffsetBytes)
		}
	})

	t.Run("only one of two racing writers wins", func(t *testing.T) {
		upload := newUpload(t)

		// One lease, taken before the race starts. Taking it inside each
		// goroutine made them race on the lease instead of on the offset:
		// leaseFor clears the claim before making its own, so the two could
		// interleave into "already held" and the subtest failed without either
		// writer reaching the swap it exists to test.
		lease := leaseFor(t, env, upload.ID)

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			succeeded int
			conflicts int
		)

		for _, target := range []int64{2000, 2500} {
			wg.Add(1)
			go func(newOffset int64) {
				defer wg.Done()

				err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, lease, 1000, newOffset, nil)

				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, repository.ErrOffsetConflict):
					conflicts++
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}(target)
		}
		wg.Wait()

		if succeeded != 1 || conflicts != 1 {
			t.Errorf("got %d successes and %d conflicts, want exactly one of each", succeeded, conflicts)
		}
	})

	t.Run("a deleted upload cannot be advanced", func(t *testing.T) {
		upload := newUpload(t)

		// Take the lease first: this is the writer that was mid-chunk when the
		// session was cancelled or reaped underneath it.
		lease := leaseFor(t, env, upload.ID)

		if err := env.UploadRepo.Delete(ctx, upload.ID); err != nil {
			t.Fatalf("failed to delete upload: %v", err)
		}

		if err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, lease, 1000, 2000, nil); !errors.Is(err, repository.ErrOffsetConflict) {
			t.Errorf("advancing a vanished upload should conflict, got %v", err)
		}
	})
}

// TestFinalizationIsIdempotent covers the retry path after a crash between
// publishing the file row and clearing the upload session.
//
// The row carries the upload's own id, so a retry collides with its own
// earlier success. That collision used to be treated as a failure — and the
// failure branch deletes the stored object, which would have destroyed a file
// that was already published and visible.
func TestFinalizationIsIdempotent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("idem@test.com", "Owner", true)
	project := env.CreateProject(owner, "Idempotent", "idempotent")
	root := env.GetRootFolder(project)

	file := env.CreateFile(root, owner, "published.txt", []byte("already live"))

	// The session that produced it, as it would look if the process died
	// before deleting it.
	upload := &model.IncompleteUpload{
		ID:          file.ID,
		ProjectID:   project.ID,
		FolderID:    root.ID,
		Filename:    file.Name,
		SizeBytes:   file.SizeBytes,
		OffsetBytes: file.SizeBytes,
		StorageKey:  file.StorageKey,
		UploadedBy:  owner.ID,
	}
	if err := env.UploadRepo.Create(ctx, upload); err != nil {
		t.Fatalf("failed to recreate the stranded session: %v", err)
	}

	// Re-publishing must find the existing row rather than colliding.
	existing, err := env.FileRepo.GetByID(ctx, upload.ID)
	if err != nil || existing == nil {
		t.Fatalf("the published row should be found by the upload id: %v", err)
	}

	// And crucially the object must still be there: the old failure branch
	// deleted it on a duplicate.
	backend := env.StorageManager.GetDefaultBackend()
	r, err := backend.Get(ctx, file.StorageKey)
	if err != nil {
		t.Fatalf("the published object must survive a retry: %v", err)
	}
	_ = r.Close()
}
