package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestUploadOffsetIsCompareAndSwap covers the concurrency boundary on staged
// block commits.
//
// A commit moves the session from the offset it read to the end of its block.
// Two requests resuming from the same offset would otherwise both succeed and
// both record their own end position, so the stored offset and checksum
// described one request's bytes while the object held an interleaving of two.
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
		if err := env.UploadRepo.Create(ctx, upload, env.Settings.Get().FileVersionLimit); err != nil {
			t.Fatalf("failed to create upload: %v", err)
		}
		return upload
	}
	stage := func(t *testing.T, upload *model.IncompleteUpload, lease uuid.UUID, offset, size int64) repository.UploadBlock {
		t.Helper()
		block := repository.UploadBlock{StorageKey: "offsets/" + uuid.NewString(), Offset: offset, Size: size}
		if err := env.UploadRepo.RegisterBlock(ctx, upload.ID, lease, block, model.StorageBackendLocal); err != nil {
			t.Fatalf("failed to register block: %v", err)
		}
		return block
	}
	offsetOf := func(t *testing.T, id uuid.UUID) int64 {
		t.Helper()
		got, err := env.UploadRepo.GetByID(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("failed to re-read upload: %v", err)
		}
		return got.OffsetBytes
	}

	t.Run("committing from the current offset succeeds", func(t *testing.T) {
		upload := newUpload(t)
		lease := leaseFor(t, env, upload.ID)

		if err := env.UploadRepo.CommitBlock(ctx, upload.ID, lease, 1000, stage(t, upload, lease, 1000, 1000), nil); err != nil {
			t.Fatalf("commit from the true offset should succeed: %v", err)
		}
		if got := offsetOf(t, upload.ID); got != 2000 {
			t.Errorf("offset = %d, want 2000", got)
		}
	})

	t.Run("committing from a stale offset is refused", func(t *testing.T) {
		upload := newUpload(t)
		lease := leaseFor(t, env, upload.ID)

		if err := env.UploadRepo.CommitBlock(ctx, upload.ID, lease, 1000, stage(t, upload, lease, 1000, 1000), nil); err != nil {
			t.Fatalf("first commit failed: %v", err)
		}

		// A second request that read the offset before the first landed.
		err := env.UploadRepo.CommitBlock(ctx, upload.ID, lease, 1000, stage(t, upload, lease, 1000, 500), nil)
		if !errors.Is(err, repository.ErrOffsetConflict) {
			t.Fatalf("stale commit should conflict, got %v", err)
		}
		if got := offsetOf(t, upload.ID); got != 2000 {
			t.Errorf("offset = %d, want 2000: a stale write must not roll it back", got)
		}
	})

	t.Run("only one of two racing writers wins", func(t *testing.T) {
		upload := newUpload(t)
		lease := leaseFor(t, env, upload.ID)
		blocks := []repository.UploadBlock{stage(t, upload, lease, 1000, 1000), stage(t, upload, lease, 1000, 1500)}

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			succeeded int
			conflicts int
		)
		for _, block := range blocks {
			wg.Add(1)
			go func(block repository.UploadBlock) {
				defer wg.Done()

				err := env.UploadRepo.CommitBlock(ctx, upload.ID, lease, 1000, block, nil)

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
			}(block)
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
		block := stage(t, upload, lease, 1000, 1000)

		if err := env.UploadRepo.Delete(ctx, upload.ID); err != nil {
			t.Fatalf("failed to delete upload: %v", err)
		}

		if err := env.UploadRepo.CommitBlock(ctx, upload.ID, lease, 1000, block, nil); !errors.Is(err, repository.ErrOffsetConflict) {
			t.Errorf("committing into a vanished upload should conflict, got %v", err)
		}
	})
}
