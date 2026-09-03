package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestRestoreRefusedWhenItWouldExceedQuota pins the trash as an undo rather
// than a second allowance.
//
// Trashed rows do not count toward the quota — that is what makes deleting free
// up space. Without a check on the way back, a member at their limit could
// delete, refill, restore, and hold twice what they were given, repeatably.
func TestRestoreRefusedWhenItWouldExceedQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("restore-quota@test.com", "Owner", true)
	project := env.CreateProject(owner, "Quota", "restore-quota")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)

	first := env.CreateFile(root, owner, "first.bin", make([]byte, 600))

	// Room for one of these, not two.
	quota := int64(1000)
	if _, err := env.DB.Pool.Exec(ctx,
		`UPDATE projects SET storage_quota_bytes = $2 WHERE id = $1`, project.ID, quota,
	); err != nil {
		t.Fatalf("failed to set the quota: %v", err)
	}

	rr := env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, first.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	// Deleting freed the space, so this fits.
	env.CreateFile(root, owner, "second.bin", make([]byte, 600))

	// Restoring the first would put the project at 1200 of 1000.
	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, first.ID), nil, token)
	if rr.Code != http.StatusInsufficientStorage {
		t.Fatalf("restore returned %d, want 507 — the trash is an undo, not a second allowance. Body: %s",
			rr.Code, rr.Body.String())
	}

	// And it is still in the trash, not half-restored.
	entries := listTrash(t, env, project.Slug, token)
	if len(entries) != 1 || entries[0].Name != "first.bin" {
		t.Errorf("trash after the refusal = %+v, want first.bin still there", entries)
	}

	// Freeing space makes the same restore work, so the refusal is about room
	// and nothing else.
	live, err := env.FileRepo.ListByFolder(ctx, root.ID)
	if err != nil || len(live) != 1 {
		t.Fatalf("expected one live file, got %d (%v)", len(live), err)
	}
	rr = env.Request(http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, live[0].ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)

	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, first.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)
}

// TestRequirePasswordAppliesToExistingLinks pins a switch that used to be
// half-off.
//
// ShareRequirePassword refused to create a passwordless link and left every
// existing one serving, so turning it on secured nothing that already existed.
// The instance's own standard, stated for ShareLinksEnabled, is that a switch
// which leaves old links working is not a switch.
func TestRequirePasswordAppliesToExistingLinks(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("share-policy@test.com", "Owner", true)
	project := env.CreateProject(owner, "Policy", "share-policy")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "public.txt", []byte("anyone with the link"))
	token := env.GetToken(owner)

	// A passwordless link, created while that was allowed.
	rr := env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/share-links", project.Slug),
		map[string]any{"resource_type": "file", "resource_id": file.ID}, token)
	env.AssertStatus(rr, http.StatusCreated)

	link := env.ParseResponse(rr)["data"].(map[string]interface{})["token"].(string)

	// It serves.
	rr = env.Request(http.MethodGet, "/api/v1/s/"+link, nil, "")
	env.AssertStatus(rr, http.StatusOK)

	// The administrator now requires passwords.
	settings := env.Settings.Get()
	settings.ShareRequirePassword = true
	if err := env.Settings.Save(ctx, settings, owner.ID); err != nil {
		t.Fatalf("failed to require passwords: %v", err)
	}

	// The existing link stops serving — on every public route, and with the
	// same 404 everything else uses so the policy cannot be used to discover
	// which tokens exist.
	for _, path := range []string{
		"/api/v1/s/" + link,
		"/api/v1/s/" + link + "/download",
		"/api/v1/s/" + link + "/contents",
	} {
		rr = env.Request(http.MethodGet, path, nil, "")
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s returned %d after the policy was switched on, want 404", path, rr.Code)
		}
	}

	// And the rendered page agrees, rather than still showing the file's name.
	rr = env.Request(http.MethodGet, "/s/"+link, nil, "")
	if rr.Code != http.StatusNotFound {
		t.Errorf("the share page returned %d, want 404", rr.Code)
	}

	// A link that does carry a password is unaffected.
	rr = env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/share-links", project.Slug),
		map[string]any{"resource_type": "file", "resource_id": file.ID, "password": "correct horse battery"}, token)
	env.AssertStatus(rr, http.StatusCreated)

	protected := env.ParseResponse(rr)["data"].(map[string]interface{})["token"].(string)

	// It asks for the password rather than vanishing: 401, not the 404 the
	// policy hands a link it will not serve at all.
	rr = env.Request(http.MethodGet, "/api/v1/s/"+protected, nil, "")
	if rr.Code == http.StatusNotFound {
		t.Errorf("a password-protected link was killed by the password policy: %d %s", rr.Code, rr.Body.String())
	}
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("protected link returned %d, want 401 asking for the password", rr.Code)
	}
}
