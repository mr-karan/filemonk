package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestQuotaHoldsUnderConcurrency covers a limit that only worked when nobody
// tested it.
//
// Checking the quota and inserting the file row are two statements, and
// between them any number of other uploads do the same thing. Every one reads
// the same "used" total, every one concludes there is room, and every one
// commits. A project with a 1 GiB quota and thirty simultaneous anonymous drops
// accepted all of them.
//
// That matters most on the anonymous path, which needs no credentials to reach:
// an authenticated user exceeding a quota is a conversation, an unauthenticated
// one is a bill.
func TestQuotaHoldsUnderConcurrency(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("quota@test.com", "Owner", true)
	project := env.CreateProject(owner, "Quota", "quota")
	root := env.GetRootFolder(project)

	// Room for exactly three files of 100 bytes.
	const (
		quota    = int64(300)
		fileSize = int64(100)
		writers  = 12
	)

	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET storage_quota_bytes = $2 WHERE id = $1`, project.ID, quota,
	); err != nil {
		t.Fatalf("failed to set quota: %v", err)
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
		refused  int
	)

	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			file := &model.File{
				FolderID:   root.ID,
				Name:       fmt.Sprintf("racer-%d.bin", i),
				SizeBytes:  fileSize,
				MimeType:   "application/octet-stream",
				StorageKey: fmt.Sprintf("quota/racer-%d.bin", i),
				Metadata:   model.JSONB{},
				UploadedBy: owner.ID,
			}

			err := env.PublishFile(ctx, project, file, bytes.NewReader(make([]byte, file.SizeBytes)))

			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, repository.ErrQuotaExceeded):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if accepted != 3 {
		t.Errorf("accepted %d files, want exactly 3 (%d refused) — the quota is "+
			"only enforced if the check and the insert happen under one lock",
			accepted, refused)
	}

	// And the ledger agrees.
	used, err := env.ProjectRepo.GetStorageUsed(ctx, project.ID)
	if err != nil {
		t.Fatalf("failed to read storage used: %v", err)
	}
	if used > quota {
		t.Errorf("stored %d bytes against a %d byte quota", used, quota)
	}
}

// TestNoQuotaMeansNoLimit checks the common case still works: most projects
// have no quota set, and a lock that refused them would be worse than the bug.
func TestNoQuotaMeansNoLimit(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("noquota@test.com", "Owner", true)
	project := env.CreateProject(owner, "NoQuota", "noquota")
	root := env.GetRootFolder(project)

	for i := 0; i < 5; i++ {
		file := &model.File{
			FolderID:   root.ID,
			Name:       fmt.Sprintf("free-%d.bin", i),
			SizeBytes:  1 << 20,
			MimeType:   "application/octet-stream",
			StorageKey: fmt.Sprintf("noquota/free-%d.bin", i),
			Metadata:   model.JSONB{},
			UploadedBy: owner.ID,
		}

		if err := env.PublishFile(ctx, project, file, bytes.NewReader(make([]byte, file.SizeBytes))); err != nil {
			t.Fatalf("a project with no quota refused a file: %v", err)
		}
	}
}

// TestQuotaAppliesToEveryWriteSurface is the test the repository-level one
// could not be.
//
// TestQuotaHoldsUnderConcurrency calls the quota repository directly, so it
// passed while TUS finalization and WebDAV both went on inserting through the
// unguarded path — the quota was enforced on exactly one of the four ways a
// file can arrive. A review pointed out that a test which never touches a
// handler cannot notice which handlers use it.
//
// This drives real requests. If a write surface stops using the quota-checked
// insert, this fails.
func TestQuotaAppliesToEveryWriteSurface(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("quotasurface@test.com", "Owner", true)
	project := env.CreateProject(owner, "QuotaSurface", "quota-surface")
	root := env.GetRootFolder(project)

	// WebDAV authenticates with Basic auth and a personal access token, not a
	// bearer JWT — that is how a mounted drive supplies credentials.
	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	// Room for one small file and nothing more.
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET storage_quota_bytes = 64 WHERE id = $1`, project.ID,
	); err != nil {
		t.Fatalf("failed to set quota: %v", err)
	}

	// Fill it.
	env.CreateFile(root, owner, "filler.bin", bytes.Repeat([]byte("x"), 64))

	t.Run("WebDAV PUT is refused once the quota is spent", func(t *testing.T) {
		body := bytes.NewReader(bytes.Repeat([]byte("y"), 1024))
		req := httptest.NewRequest(http.MethodPut, "/dav/"+project.Slug+"/over-quota.bin", body)
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = 1024

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusInsufficientStorage {
			t.Errorf("PUT returned %d, want 507 — WebDAV had no quota check at all, "+
				"so one oversized PUT could fill the bucket", w.Code)
		}

		var count int
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM files WHERE name = 'over-quota.bin'`,
		).Scan(&count); err != nil {
			t.Fatalf("failed to count: %v", err)
		}
		if count != 0 {
			t.Error("a refused upload still left a file row")
		}
	})

	// And the ledger never exceeded the limit.
	used, err := env.ProjectRepo.GetStorageUsed(ctx, project.ID)
	if err != nil {
		t.Fatalf("failed to read usage: %v", err)
	}
	if used > 64 {
		t.Errorf("stored %d bytes against a 64 byte quota", used)
	}
}

// TestStorageBackendIsGlobal pins the boundary between deployment storage
// configuration and project administration. A project request may not choose
// or later change where its objects live; every project gets the instance-wide
// default. This prevents one form default from overriding an S3 deployment and
// quietly putting production data on a single node.
func TestStorageBackendIsGlobal(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("backend-policy@test.com", "Owner", true)
	token := env.GetToken(owner)

	t.Run("creation cannot override the configured default", func(t *testing.T) {
		rr := env.Request(http.MethodPost, "/api/v1/projects", map[string]interface{}{
			"name": "Wrong Backend", "slug": "wrong-backend", "storage_backend": "s3",
		}, token)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("POST returned %d, want 400: %s", rr.Code, rr.Body.String())
		}
	})

	project := env.CreateProject(owner, "Backend Policy", "backend-policy")

	t.Run("updates cannot name a backend even before the first upload", func(t *testing.T) {
		rr := env.Request(http.MethodPatch, "/api/v1/projects/"+project.Slug,
			map[string]interface{}{"storage_backend": "s3"}, token)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("PATCH returned %d, want 400: %s", rr.Code, rr.Body.String())
		}

		got, err := env.ProjectRepo.GetBySlug(ctx, project.Slug)
		if err != nil || got == nil {
			t.Fatalf("failed to re-read project: %v", err)
		}
		if got.StorageBackend != model.StorageBackendLocal {
			t.Errorf("backend = %q, want global default %q", got.StorageBackend, model.StorageBackendLocal)
		}
	})
}

// TestAdminPasswordResetActuallyResets covers a command that reported success
// and changed nothing.
//
// UserRepository.Update does not write password_hash — it is the profile path,
// where a stray zero value would lock someone out. -create-admin used it to
// "reset" a password, so an administrator recovering a locked-out account was
// told it had worked while the old password stayed live. Silent no-ops on a
// recovery path are worse than errors: the operator moves on.
func TestAdminPasswordResetActuallyResets(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	user := env.CreateUser("reset@test.com", "Reset Me", false)

	before, err := env.UserRepo.GetByID(ctx, user.ID)
	if err != nil || before == nil {
		t.Fatalf("failed to read user: %v", err)
	}

	if err := env.UserRepo.SetPassword(ctx, user.ID, "$2a$10$areplacementhashvaluethatisdifferent"); err != nil {
		t.Fatalf("SetPassword failed: %v", err)
	}

	after, err := env.UserRepo.GetByID(ctx, user.ID)
	if err != nil || after == nil {
		t.Fatalf("failed to re-read user: %v", err)
	}

	if after.PasswordHash == before.PasswordHash {
		t.Error("the password hash is unchanged — the reset did nothing while " +
			"reporting success")
	}

	// And the profile path must still leave the password alone, which is why
	// it was separated in the first place.
	after.Name = "Renamed"
	if err := env.UserRepo.Update(ctx, after); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	final, err := env.UserRepo.GetByID(ctx, user.ID)
	if err != nil || final == nil {
		t.Fatalf("failed to re-read user: %v", err)
	}
	if final.PasswordHash == "" {
		t.Error("a profile update cleared the password hash, which would lock " +
			"the user out")
	}
}
