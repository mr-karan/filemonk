package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestUploadLeaseSerializesChunks covers the gap the offset swap could not.
//
// Compare-and-swap protects the database row, but the bytes reach object
// storage *before* the swap is attempted. Two PATCH requests resuming from the
// same offset therefore both write to the store, and for a multipart upload
// both derive the same part number from that offset — so the store keeps
// whichever landed last, which need not be the one whose ETag and checksum the
// winning swap recorded. The session then either fails to complete or
// completes with a checksum that does not describe its own bytes.
//
// The lease covers the storage write as well, so the second request is turned
// away before it writes anything.
func TestUploadLeaseSerializesChunks(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("lease@test.com", "Owner", true)
	project := env.CreateProject(owner, "Leases", "leases")
	root := env.GetRootFolder(project)

	newUpload := func(t *testing.T) *model.IncompleteUpload {
		t.Helper()

		upload := &model.IncompleteUpload{
			ProjectID:   project.ID,
			FolderID:    root.ID,
			Filename:    "leased.bin",
			SizeBytes:   3000,
			OffsetBytes: 1000,
			StorageKey:  "leases/leased.bin",
			UploadedBy:  owner.ID,
		}
		if err := env.UploadRepo.Create(ctx, upload); err != nil {
			t.Fatalf("failed to create upload: %v", err)
		}
		return upload
	}

	t.Run("a second writer is refused while the first holds the lease", func(t *testing.T) {
		upload := newUpload(t)

		first, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute)
		if err != nil {
			t.Fatalf("first acquire failed: %v", err)
		}

		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute); !errors.Is(err, repository.ErrUploadBusy) {
			t.Fatalf("a held upload should be busy, got %v", err)
		}

		// And is available again once released.
		if err := env.UploadRepo.ReleaseLease(ctx, upload.ID, first); err != nil {
			t.Fatalf("release failed: %v", err)
		}
		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute); err != nil {
			t.Fatalf("acquire after release failed: %v", err)
		}
	})

	t.Run("exactly one of many racing writers gets in", func(t *testing.T) {
		upload := newUpload(t)

		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			granted int
			busy    int
		)

		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()

				_, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute)

				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					granted++
				case errors.Is(err, repository.ErrUploadBusy):
					busy++
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
		wg.Wait()

		if granted != 1 {
			t.Errorf("%d writers were granted the lease, want exactly 1 (%d refused)", granted, busy)
		}
	})

	t.Run("an expired lease is taken over rather than stranding the upload", func(t *testing.T) {
		upload := newUpload(t)

		// A server killed mid-chunk never releases. The upload must not be
		// locked out forever because of it.
		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Millisecond); err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)

		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute); err != nil {
			t.Fatalf("an expired lease should be reclaimable, got %v", err)
		}
	})

	t.Run("a stale holder cannot write its result after being taken over", func(t *testing.T) {
		upload := newUpload(t)

		stale, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Millisecond)
		if err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)

		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute); err != nil {
			t.Fatalf("takeover failed: %v", err)
		}

		// The new holder advances the session. This is why the offset swap is
		// kept alongside the lease: the old holder is still running.
		if err := env.UploadRepo.AdvanceOffset(ctx, upload.ID, leaseFor(t, env, upload.ID), 1000, 2000, nil); err != nil {
			t.Fatalf("new holder could not advance: %v", err)
		}

		if err := env.UploadRepo.BeginFinalizing(ctx, upload.ID, stale, 1000); !errors.Is(err, repository.ErrOffsetConflict) {
			t.Errorf("a superseded holder must not be able to finalize, got %v", err)
		}
	})

	t.Run("the vanished session is distinguished from the busy one", func(t *testing.T) {
		upload := newUpload(t)

		if err := env.UploadRepo.Delete(ctx, upload.ID); err != nil {
			t.Fatalf("delete failed: %v", err)
		}

		// Busy is worth retrying; gone is not. Reporting both the same way
		// would have clients retrying a session that will never come back.
		if _, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute); !errors.Is(err, repository.ErrOffsetConflict) {
			t.Errorf("a deleted upload should report as gone, got %v", err)
		}
	})
}

// TestFinalizationDoesNotStrandTheUpload covers the ordering that made a
// failed finalization unrecoverable.
//
// The offset was advanced to size_bytes before the object was completed and
// the file row written. A failure in either left the session sitting at a
// terminal offset with no object and no row: a client resuming from it had
// nothing left to send, and every retry was rejected as a duplicate.
func TestFinalizationDoesNotStrandTheUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("finalize@test.com", "Owner", true)
	project := env.CreateProject(owner, "Finalize", "finalize")
	root := env.GetRootFolder(project)

	upload := &model.IncompleteUpload{
		ProjectID:   project.ID,
		FolderID:    root.ID,
		Filename:    "final.bin",
		SizeBytes:   2000,
		OffsetBytes: 1000,
		StorageKey:  "finalize/final.bin",
		UploadedBy:  owner.ID,
	}
	if err := env.UploadRepo.Create(ctx, upload); err != nil {
		t.Fatalf("failed to create upload: %v", err)
	}

	lease, err := env.UploadRepo.AcquireLease(ctx, upload.ID, time.Minute)
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}

	if err := env.UploadRepo.BeginFinalizing(ctx, upload.ID, lease, 1000); err != nil {
		t.Fatalf("begin finalizing failed: %v", err)
	}

	got, err := env.UploadRepo.GetByID(ctx, upload.ID)
	if err != nil || got == nil {
		t.Fatalf("failed to re-read upload: %v", err)
	}

	if got.Status != "finalizing" {
		t.Errorf("status = %q, want finalizing", got.Status)
	}

	// The offset is what a resuming client reads. It must still point at the
	// last chunk, because that chunk's work has not been made durable yet.
	if got.OffsetBytes != 1000 {
		t.Errorf("offset = %d, want 1000 — advancing it before the object and "+
			"row exist leaves the client with nothing to resume", got.OffsetBytes)
	}

	// And the retry that follows a failed finalization must be accepted rather
	// than refused for having already begun.
	if err := env.UploadRepo.BeginFinalizing(ctx, upload.ID, lease, 1000); err != nil {
		t.Errorf("re-finalizing after a failure should be allowed, got %v", err)
	}
}

// leaseFor takes the current lease on an upload so a repository-level test can
// act as its holder.
//
// The offset swap is scoped to the lease token, so a test that invented one
// would be asserting on a rejection it caused itself.
func leaseFor(t *testing.T, env *testutil.TestEnv, id uuid.UUID) uuid.UUID {
	t.Helper()

	// Clear any existing claim first: these tests drive the repository directly
	// rather than through the handler, so there is no holder to wait for.
	if _, err := env.DB.Pool.Exec(context.Background(),
		`UPDATE incomplete_uploads SET lease_token = NULL, lease_expires_at = NULL WHERE id = $1`, id,
	); err != nil {
		t.Fatalf("failed to clear lease: %v", err)
	}

	token, err := env.UploadRepo.AcquireLease(context.Background(), id, time.Minute)
	if err != nil {
		t.Fatalf("failed to take lease: %v", err)
	}
	return token
}
