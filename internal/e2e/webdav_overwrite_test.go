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

	_, pat, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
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
	live, err := env.Tree.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list files: %v", err)
	}
	if len(live) != 1 {
		t.Fatalf("live files = %d, want 1 (the archived version must not be live)", len(live))
	}
	if live[0].SizeBytes != int64(len(replacement)) {
		t.Errorf("live size = %d, want %d", live[0].SizeBytes, len(replacement))
	}

	entries, err := env.Tree.Revisions(ctx, project.ID, live[0].ID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("versions: %v %v", entries, err)
	}
	archived, err := env.Tree.RevisionObject(ctx, project.ID, live[0].ID, entries[1].ID)
	if err != nil || archived == nil {
		t.Fatalf("old version: %v", err)
	}
	archivedKey := archived.StorageKey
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

	rr := env.Request(http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/files/%s/revisions/%s/restore", project.Slug, live[0].ID, entries[1].ID), map[string]string{"expected_revision_id": live[0].RevisionID.String()}, token)
	env.AssertStatus(rr, http.StatusOK)

	after, err := env.Tree.ListByFolder(ctx, root.ID)
	if err != nil {
		t.Fatalf("failed to list files after the restore: %v", err)
	}
	if len(after) != 1 || after[0].ID != live[0].ID || after[0].RevisionNumber != 3 {
		t.Fatalf("restore changed logical identity or lost history: %+v", after)
	}
}

func TestWebDAVOverwriteNeedsDeletePermission(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("dav-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Perms", "dav-perms")
	root := env.GetRootFolder(project)
	inbox := env.CreateFolder(project, owner, "inbox", &root.ID)
	path := "inbox/shared.txt"

	_, ownerPAT, err := env.PATRepo.Create(ctx, owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("failed to create the owner token: %v", err)
	}
	if w := davPut(t, env, project.Slug, path, owner.Email, ownerPAT, []byte("original")); w.Code != http.StatusCreated {
		t.Fatalf("setup PUT returned %d: %s", w.Code, w.Body.String())
	}

	editor := env.CreateUser("dav-editor@test.com", "Editor", false)
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	editorPAT := davMovePAT(t, env, editor)
	if w := davPut(t, env, project.Slug, path, editor.Email, editorPAT, []byte("edited")); w.Code != http.StatusNoContent {
		t.Fatalf("an editor could not overwrite: %d %s", w.Code, w.Body.String())
	}

	uploader := env.CreateUser("dav-uploader@test.com", "Uploader", false)
	env.AddMember(project.ID, uploader.ID, model.RoleViewer)
	if err := env.CreateShareGrant(ctx, &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: inbox.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: uploader.ID, Role: model.RoleUploader, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatalf("failed to create uploader grant: %v", err)
	}
	uploaderPAT := davMovePAT(t, env, uploader)
	if w := davPut(t, env, project.Slug, "inbox/new.txt", uploader.Email, uploaderPAT, []byte("new file")); w.Code != http.StatusCreated {
		t.Fatalf("uploader could not create a file: %d %s", w.Code, w.Body.String())
	}
	if w := davPut(t, env, project.Slug, path, uploader.Email, uploaderPAT, []byte("nope")); w.Code != http.StatusForbidden {
		t.Errorf("uploader overwrite returned %d, want 403: %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/dav/"+project.Slug+"/"+path, nil)
	req.SetBasicAuth(owner.Email, ownerPAT)
	w := httptest.NewRecorder()
	env.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "edited" {
		t.Errorf("file after refused overwrite returned %d with %q, want 200 with edited", w.Code, w.Body.String())
	}
}
