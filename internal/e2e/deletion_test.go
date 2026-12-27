package e2e

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage/storagetest"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestProjectDeletionLeavesNothingBehind covers what a 204 from
// DELETE /projects/{slug} is supposed to mean.
//
// It used to mean only that one row had gone. Every object stayed in the
// bucket with nothing left that knew its key; every share link stayed live,
// unlistable and unrevocable; and each of those links still held its creator
// down through a RESTRICT reference, so deleting the person who made them
// failed with an opaque 500 and no row an administrator could find.
func TestProjectDeletionLeavesNothingBehind(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	admin := env.CreateUser("deletion-admin@test.com", "Admin", true)
	creator := env.CreateUser("deletion-creator@test.com", "Creator", false)
	project := env.CreateProject(creator, "Doomed", "doomed")
	root := env.GetRootFolder(project)

	live := env.CreateFile(root, creator, "live.txt", []byte("still current"))
	expired := env.CreateFile(root, creator, "expired.txt", []byte("past its ttl"))
	expireFile(t, env, expired.ID)

	creatorToken := env.GetToken(creator)

	rr := env.Request("POST", "/api/v1/projects/doomed/share-links", map[string]any{
		"resource_type": "file",
		"resource_id":   live.ID,
	}, creatorToken)
	env.AssertStatus(rr, http.StatusCreated)

	backend := env.StorageManager.GetDefaultBackend()

	rr = env.Request("DELETE", "/api/v1/projects/doomed", nil, creatorToken)
	env.AssertStatus(rr, http.StatusNoContent)

	t.Run("its objects are removed from storage", func(t *testing.T) {
		// The delete queues the objects; the object reaper removes them once
		// the grace period passes. Draining stands in for that wait.
		env.DrainObjectDeletions(t)

		// Asserted against the backend, not the database: the rows are gone
		// either way, and the rows going is precisely what used to hide this.
		for _, file := range []*model.File{live, expired} {
			exists, err := backend.Exists(ctx, file.StorageKey)
			if err != nil || exists {
				t.Errorf("object %s survived the project delete (exists=%v err=%v)", file.Name, exists, err)
			}
		}
	})

	t.Run("no share link rows are left behind", func(t *testing.T) {
		var count int
		if err := env.DB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM share_links`).Scan(&count); err != nil {
			t.Fatalf("failed to count share links: %v", err)
		}
		if count != 0 {
			t.Errorf("%d share link(s) outlived the project they belonged to", count)
		}
	})

	t.Run("its creator can still be deleted", func(t *testing.T) {
		// The link the creator made is the only thing that ever referenced
		// them here, and it is gone with the project. An instance admin
		// removing a departing employee must not be blocked by it.
		rr := env.Request("DELETE", "/api/v1/users/"+creator.ID.String(), nil, env.GetToken(admin))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("deleting the creator returned %d: %s", rr.Code, rr.Body.String())
		}
	})
}

// TestUserDeletionPreservesAuthoredContent covers established accounts. User
// IDs are attribution on projects, folders, files, teams, and grants, so a
// physical DELETE was blocked by those RESTRICT references and surfaced as an
// opaque 500. Removing an account must revoke access without erasing its work.
func TestUserDeletionPreservesAuthoredContent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	admin := env.CreateUser("account-delete-admin@test.com", "Admin", true)
	departing := env.CreateUser("departing@test.com", "Departing", false)
	project := env.CreateProject(departing, "Kept", "kept")
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET created_by_user_id = $2 WHERE id = $1`,
		project.ID,
		departing.ID,
	); err != nil {
		t.Fatalf("failed to record project attribution: %v", err)
	}
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, departing, "kept.txt", []byte("keep me"))
	departingToken := env.GetToken(departing)

	rr := env.Request("POST", "/api/v1/projects/kept/share-links", map[string]any{
		"resource_type": "file",
		"resource_id":   file.ID,
	}, departingToken)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("DELETE", "/api/v1/users/"+departing.ID.String(), nil, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusNoContent)

	if user, err := env.UserRepo.GetByID(ctx, departing.ID); err != nil {
		t.Fatalf("failed to look up deleted account: %v", err)
	} else if user != nil {
		t.Fatal("deleted account is still available")
	}

	kept, err := env.ProjectRepo.GetBySlug(ctx, project.Slug)
	if err != nil {
		t.Fatalf("failed to look up surviving project: %v", err)
	}
	if kept == nil {
		t.Fatal("deleting the account deleted its project")
	}
	if kept.CreatedByUserID == nil || *kept.CreatedByUserID != departing.ID {
		t.Errorf("project creator = %v, want deleted account %s",
			kept.CreatedByUserID, departing.ID)
	}

	var fileCount, linkCount int
	if err := env.DB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM files WHERE id = $1`, file.ID).Scan(&fileCount); err != nil {
		t.Fatalf("failed to count surviving file: %v", err)
	}
	if fileCount != 1 {
		t.Errorf("surviving file count = %d, want 1", fileCount)
	}
	if err := env.DB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM share_links WHERE created_by = $1`, departing.ID).Scan(&linkCount); err != nil {
		t.Fatalf("failed to count revoked share links: %v", err)
	}
	if linkCount != 0 {
		t.Errorf("live share links owned by deleted account = %d, want 0", linkCount)
	}

	var deleted, timestampsMatch bool
	var storedEmail string
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT deleted_at IS NOT NULL, email, updated_at = deleted_at
		 FROM users WHERE id = $1`,
		departing.ID,
	).Scan(&deleted, &storedEmail, &timestampsMatch); err != nil {
		t.Fatalf("failed to inspect deleted account row: %v", err)
	}
	if !deleted || storedEmail == departing.Email {
		t.Errorf("account was not anonymised (deleted=%v email=%q)", deleted, storedEmail)
	}
	if !timestampsMatch {
		t.Error("deleted account row did not refresh updated_at")
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, departingToken)
	env.AssertStatus(rr, http.StatusUnauthorized)

	rr = env.Request("DELETE", "/api/v1/users/"+departing.ID.String(), nil, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusNotFound)

	rr = env.Request("POST", "/api/v1/users", map[string]any{
		"name":  "Replacement",
		"email": departing.Email,
	}, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusCreated)
}

// TestFolderPurgeRemovesExpiredObjects covers the window between a file's TTL
// passing and the ttl reaper running.
//
// The delete that destroys a folder is now the purge, and it walks the same
// trap: a listing that hides expired rows would let a file that expired half
// an hour ago have its row cascaded away and its object left in the bucket —
// and the reaper, which finds objects through rows, could never see it again.
//
// Deleting the folder first is what puts it where purge can reach it, and is
// itself the check that the delete no longer touches storage.
func TestFolderPurgeRemovesExpiredObjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("folder-deletion@test.com", "Owner", false)
	project := env.CreateProject(owner, "Sweep", "sweep")
	root := env.GetRootFolder(project)

	folder := env.CreateFolder(project, owner, "archive", &root.ID)
	nested := env.CreateFolder(project, owner, "old", &folder.ID)

	live := env.CreateFile(folder, owner, "live.txt", []byte("still current"))
	expired := env.CreateFile(nested, owner, "expired.txt", []byte("past its ttl"))
	expireFile(t, env, expired.ID)

	backend := env.StorageManager.GetDefaultBackend()

	rr := env.Request("DELETE",
		fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, folder.ID), nil, env.GetToken(owner))
	env.AssertStatus(rr, http.StatusNoContent)

	for _, file := range []*model.File{live, expired} {
		exists, err := backend.Exists(ctx, file.StorageKey)
		if err != nil || !exists {
			t.Fatalf("object %s did not survive the delete (exists=%v, err=%v) — "+
				"nothing could be restored from the trash", file.Name, exists, err)
		}
	}

	rr = env.Request("DELETE",
		fmt.Sprintf("/api/v1/projects/%s/trash/%s", project.Slug, folder.ID), nil, env.GetToken(owner))
	env.AssertStatus(rr, http.StatusNoContent)

	env.DrainObjectDeletions(t)

	for _, file := range []*model.File{live, expired} {
		exists, err := backend.Exists(ctx, file.StorageKey)
		if err != nil || exists {
			t.Errorf("object %s survived the purge (exists=%v err=%v)", file.Name, exists, err)
		}
	}
}

// TestFailedObjectDeletionIsRetriedNotLost pins what happens when storage
// refuses.
//
// This used to be a goroutine that logged the key and moved on: the caller was
// not told, the rows were already gone, and the only trace of the object was a
// line in a log nobody reads. A process that stopped before writing it lost
// even that, and the reconciler could never find the object because it walks
// rows.
//
// The deletion is now a committed queue row. A failure records the cause and
// pushes the retry out; the object stays accounted for until it is actually
// gone.
func TestFailedObjectDeletionIsRetriedNotLost(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("delete-fault@test.com", "Owner", false)
	project := env.CreateProject(owner, "Faulty", "faulty-delete")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "stuck.txt", []byte("storage will refuse"))

	inner := env.StorageManager.GetDefaultBackend()
	faulty := storagetest.NewFaultyBackend(inner)
	faulty.FailNext("Delete", 1)
	env.StorageManager.RegisterBackend(model.StorageBackendLocal, faulty)

	rr := env.Request("DELETE", "/api/v1/projects/"+project.Slug, nil, env.GetToken(owner))
	env.AssertStatus(rr, http.StatusNoContent)

	if _, err := env.DB.Pool.Exec(ctx, `UPDATE pending_object_deletions SET delete_after = NOW() - INTERVAL '1 minute'`); err != nil {
		t.Fatal(err)
	}
	reaper := jobs.NewObjectReaperJob(env.ObjectDeletionRepo, env.StorageManager, slog.New(slog.DiscardHandler))
	if _, err := reaper.Run(ctx); !errors.Is(err, storagetest.ErrInjected) {
		t.Errorf("run that could not delete the object returned %v, want the storage failure", err)
	}

	// The object really did survive, or the rest proves nothing.
	exists, err := inner.Exists(ctx, file.StorageKey)
	if err != nil {
		t.Fatalf("failed to check object: %v", err)
	}
	if !exists {
		t.Fatal("the injected failure did not take effect, so this proved nothing")
	}

	// And it is still queued, with the reason recorded, rather than forgotten.
	var attempts int
	var lastError *string
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT attempts, last_error FROM pending_object_deletions WHERE storage_key = $1`,
		file.StorageKey,
	).Scan(&attempts, &lastError); err != nil {
		t.Fatalf("the failed deletion was dropped from the queue: %v", err)
	}
	if attempts < 1 {
		t.Errorf("attempts = %d, want at least 1", attempts)
	}
	if lastError == nil || *lastError == "" {
		t.Error("the failure was recorded with no reason")
	}

	// The next pass succeeds, because storage was only failing once.
	env.DrainObjectDeletions(t)

	if exists, err := inner.Exists(ctx, file.StorageKey); err != nil || exists {
		t.Errorf("the retry did not remove the object (exists=%v err=%v)", exists, err)
	}
}

// expireFile backdates a file's TTL to a moment the reaper has not reached
// yet: the row is still there, and every ordinary listing already ignores it.
func expireFile(t *testing.T, env *testutil.TestEnv, id uuid.UUID) {
	t.Helper()
	if _, err := env.DB.Pool.Exec(context.Background(),
		`UPDATE files SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, id,
	); err != nil {
		t.Fatalf("failed to expire file: %v", err)
	}
}
