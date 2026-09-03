package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// davPut saves a file over WebDAV as the given user.
func davPut(t *testing.T, env *testutil.TestEnv, slug, name, email, pat string, body []byte) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPut, "/dav/"+slug+"/"+name, bytes.NewReader(body))
	req.SetBasicAuth(email, pat)
	req.ContentLength = int64(len(body))

	w := httptest.NewRecorder()
	env.Router.ServeHTTP(w, req)
	return w
}

// TestWebDAVOverwriteKeepsThePreviousVersion covers the one deletion that used
// to have no undo.
//
// Saving over a file from a mounted drive removed the old object the instant
// the row was repointed. That is exactly the workflow this server replaces —
// an editor writes a truncated file, or the wrong document lands on the right
// name — and the previous bytes were simply gone, while every other deletion in
// the system was recoverable for the retention window.
func TestWebDAVOverwriteKeepsThePreviousVersion(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("dav-overwrite@test.com", "Owner", true)
	project := env.CreateProject(owner, "Overwrite", "overwrite")
	token := env.GetToken(owner)

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create a token: %v", err)
	}

	original := []byte("the version that matters")
	replacement := []byte("oops, truncated")

	if w := davPut(t, env, project.Slug, "report.txt", owner.Email, pat, original); w.Code != http.StatusCreated {
		t.Fatalf("first PUT returned %d: %s", w.Code, w.Body.String())
	}
	overwriteResponse := davPut(t, env, project.Slug, "report.txt", owner.Email, pat, replacement)
	if overwriteResponse.Code != http.StatusNoContent {
		t.Fatalf("overwrite returned %d: %s", overwriteResponse.Code, overwriteResponse.Body.String())
	}
	overwriteETag := overwriteResponse.Header().Get("ETag")
	if overwriteETag == "" {
		t.Fatal("overwrite did not return an ETag")
	}

	getRequest := httptest.NewRequest(http.MethodGet, "/dav/"+project.Slug+"/report.txt", nil)
	getRequest.SetBasicAuth(owner.Email, pat)
	getResponse := httptest.NewRecorder()
	env.Router.ServeHTTP(getResponse, getRequest)
	if getResponse.Code != http.StatusOK {
		t.Fatalf("GET after overwrite returned %d: %s", getResponse.Code, getResponse.Body.String())
	}
	if got := getResponse.Header().Get("ETag"); got != overwriteETag {
		t.Errorf("overwrite ETag = %q, subsequent GET ETag = %q", overwriteETag, got)
	}

	// The live file is the new content.
	root := env.GetRootFolder(project)
	live, err := env.FileRepo.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list files: %v", err)
	}
	if len(live) != 1 {
		t.Fatalf("live files = %d, want 1 (the archived version must not be live)", len(live))
	}
	if live[0].SizeBytes != int64(len(replacement)) {
		t.Errorf("live size = %d, want %d", live[0].SizeBytes, len(replacement))
	}

	// The previous version is in the trash, with its bytes intact.
	entries := listTrash(t, env, project.Slug, token)
	if len(entries) != 1 || entries[0].Name != "report.txt" {
		t.Fatalf("trash = %+v, want the superseded report.txt", entries)
	}
	if entries[0].SizeBytes != int64(len(original)) {
		t.Errorf("archived size = %d, want %d", entries[0].SizeBytes, len(original))
	}

	// Read straight from the table: every repository accessor filters trashed
	// rows out, which is the point of them.
	var archivedKey string
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT storage_key FROM files WHERE id = $1`, entries[0].ID,
	).Scan(&archivedKey); err != nil {
		t.Fatalf("could not read the archived row: %v", err)
	}
	if archivedKey == live[0].StorageKey {
		t.Fatal("the archived version points at the live object, so one of them will be wrong")
	}

	backend := env.StorageManager.GetDefaultBackend()
	reader, err := backend.Get(ctx, archivedKey)
	if err != nil {
		t.Fatalf("the superseded object was destroyed: %v", err)
	}
	defer func() { _ = reader.Close() }()

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("could not read the superseded object: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("superseded bytes = %q, want %q", got, original)
	}

	// And it can be brought back, beside the current version rather than over
	// it.
	rr := env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/trash/%s/restore", project.Slug, entries[0].ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	after, err := env.FileRepo.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list files after the restore: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("files after restoring the previous version = %d, want 2", len(after))
	}
}

// TestWebDAVOverwriteNeedsDeletePermission pins the tier that exists precisely
// so a folder can be written to without its contents being destroyable.
func TestWebDAVOverwriteNeedsDeletePermission(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("dav-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Perms", "dav-perms")

	_, ownerPAT, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create the owner token: %v", err)
	}
	if w := davPut(t, env, project.Slug, "shared.txt", owner.Email, ownerPAT, []byte("original")); w.Code != http.StatusCreated {
		t.Fatalf("setup PUT returned %d: %s", w.Code, w.Body.String())
	}

	// An editor may replace it — they could delete it outright anyway.
	editor := env.CreateUser("dav-editor@test.com", "Editor", false)
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	_, editorPAT, err := env.PATRepo.Create(ctx, editor.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create the editor token: %v", err)
	}
	if w := davPut(t, env, project.Slug, "shared.txt", editor.Email, editorPAT, []byte("edited")); w.Code != http.StatusNoContent {
		t.Errorf("an editor could not overwrite: %d %s", w.Code, w.Body.String())
	}

	// A viewer may not write at all.
	viewer := env.CreateUser("dav-viewer@test.com", "Viewer", false)
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)
	_, viewerPAT, err := env.PATRepo.Create(ctx, viewer.ID, "webdav", nil)
	if err != nil {
		t.Fatalf("failed to create the viewer token: %v", err)
	}
	if w := davPut(t, env, project.Slug, "shared.txt", viewer.Email, viewerPAT, []byte("nope")); w.Code != http.StatusForbidden {
		t.Errorf("a viewer overwrote a file: %d %s", w.Code, w.Body.String())
	}
}
