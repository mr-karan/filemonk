package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestUploadLimitAppliesToEveryEntrance covers a setting that only held on some
// of the ways in.
//
// The admin settings page describes max_file_size_bytes as "largest single
// upload accepted". It was enforced on TUS and on anonymous drops, and nowhere
// else: WebDAV had no size check at all, and uploads through a share grant used
// a hardcoded 2 GiB. So a 1 MiB instance limit still let a much larger file in
// through a mounted drive, and raising the limit to 10 GiB still refused
// anything over 2 GiB through a share.
//
// A limit that holds on some entrances is not a limit — it is a suggestion with
// a documentation page.
func TestUploadLimitAppliesToEveryEntrance(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("limits@test.com", "Owner", true)
	project := env.CreateProject(owner, "Limits", "limits")

	// The smallest ceiling the settings will accept: the maximum cannot be
	// below the chunk size, and the chunk size cannot go under S3's 5 MiB
	// multipart minimum.
	settings := env.Settings.Get()
	settings.MaxFileSizeBytes = 6 << 20
	if err := env.Settings.Save(ctx, settings, owner.ID); err != nil {
		t.Fatalf("failed to set the upload limit: %v", err)
	}

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{})
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	oversized := bytes.Repeat([]byte("x"), 7<<20)

	t.Run("WebDAV refuses a file over the limit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut,
			"/dav/"+project.Slug+"/too-big.bin", bytes.NewReader(oversized))
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = int64(len(oversized))

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("PUT returned %d, want 413 — WebDAV had no size check, so a "+
				"mounted drive was the way around the instance limit", w.Code)
		}

		var count int
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM files WHERE name = 'too-big.bin'`).Scan(&count); err != nil {
			t.Fatalf("failed to count: %v", err)
		}
		if count != 0 {
			t.Error("the refused upload still created a file row")
		}
	})

	t.Run("WebDAV accepts a file within the limit", func(t *testing.T) {
		small := []byte("small enough")

		req := httptest.NewRequest(http.MethodPut,
			"/dav/"+project.Slug+"/small.bin", bytes.NewReader(small))
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = int64(len(small))

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusCreated && w.Code != http.StatusNoContent {
			t.Fatalf("PUT returned %d, want it accepted: %s", w.Code, w.Body.String())
		}
	})

	t.Run("the retention default reaches a WebDAV upload", func(t *testing.T) {
		// A file arriving over WebDAV used to get no expiry at all, so a
		// mounted drive was also the way around the retention policy.
		settings := env.Settings.Get()
		settings.DefaultTTLDays = 7
		if err := env.Settings.Save(ctx, settings, owner.ID); err != nil {
			t.Fatalf("failed to set retention: %v", err)
		}

		req := httptest.NewRequest(http.MethodPut,
			"/dav/"+project.Slug+"/kept.bin", bytes.NewReader([]byte("keep me briefly")))
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = 15

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)
		if w.Code != http.StatusCreated && w.Code != http.StatusNoContent {
			t.Fatalf("PUT returned %d: %s", w.Code, w.Body.String())
		}

		var expires *string
		if err := env.DB.Pool.QueryRow(ctx,
			`SELECT expires_at::text FROM files WHERE name = 'kept.bin'`).Scan(&expires); err != nil {
			t.Fatalf("failed to read the file: %v", err)
		}
		if expires == nil {
			t.Error("the file has no expiry — the retention setting did not reach " +
				"this upload path, so files arriving this way are kept forever")
		}
	})
}

// TestTeamFileSizeLimitIsEnforced covers a limit that was resolved, displayed,
// and never applied.
//
// Teams can set a maximum file size, the admin pages showed it against each
// project, and every upload path went on reading the instance-wide setting. A
// limit an administrator can set and see, that nothing checks, is the same
// class of defect as the settings that only applied to some upload paths — and
// harder to notice, because the number on the page looks right.
func TestTeamFileSizeLimitIsEnforced(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("teamlimit@test.com", "Owner", true)
	project := env.CreateProject(owner, "Team Limit", "team-limit")
	group := env.CreateGroup(owner, "Restricted")

	// The instance allows far more than the team does; the team's ceiling is
	// the one that must apply.
	settings := env.Settings.Get()
	settings.MaxFileSizeBytes = 100 << 20
	if err := env.Settings.Save(ctx, settings, owner.ID); err != nil {
		t.Fatalf("failed to set the instance limit: %v", err)
	}

	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE groups SET max_file_size_bytes = $2 WHERE id = $1`, group.ID, 6<<20,
	); err != nil {
		t.Fatalf("failed to set the team limit: %v", err)
	}
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET owner_group_id = $2 WHERE id = $1`, project.ID, group.ID,
	); err != nil {
		t.Fatalf("failed to set the owning team: %v", err)
	}

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{})
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	t.Run("WebDAV honours the team ceiling, not the instance one", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), 7<<20)

		req := httptest.NewRequest(http.MethodPut,
			"/dav/"+project.Slug+"/over-team-limit.bin", bytes.NewReader(body))
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = int64(len(body))

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("PUT returned %d, want 413 — the instance allows 100 MiB but "+
				"the owning team allows 6 MiB, and the team's limit is the one "+
				"an administrator set for this project", w.Code)
		}
	})

	t.Run("a file within the team ceiling is accepted", func(t *testing.T) {
		body := []byte("comfortably small")

		req := httptest.NewRequest(http.MethodPut,
			"/dav/"+project.Slug+"/within.bin", bytes.NewReader(body))
		req.SetBasicAuth(owner.Email, pat)
		req.ContentLength = int64(len(body))

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusCreated && w.Code != http.StatusNoContent {
			t.Errorf("PUT returned %d: %s", w.Code, w.Body.String())
		}
	})
}
