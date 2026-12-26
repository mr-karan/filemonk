package e2e

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestAbandonedReplacementReservesOnlyUploaderQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	editor := env.CreateUser("editor@example.test", "Editor", true)
	owner := env.CreateUser("owner@example.test", "Owner", false)
	editorToken, ownerToken := env.GetToken(editor), env.GetToken(owner)
	project := env.CreateProject(owner, "Shared project", "shared-project")
	base := "/api/v1/projects/" + project.Slug
	file := env.CreateFile(env.GetRootFolder(project), owner, "original.txt", []byte("old"))
	saveWorkspaceSettings(t, env, editorToken, map[string]any{"user_quota_bytes": 10})

	start := sendStorageRequest(env, limitTUSStart(base, editorToken, map[string]string{
		"filename": file.Name, "conflict_policy": "replace",
		"replace_file_id": file.ID.String(), "expected_revision_id": file.RevisionID.String(),
	}))
	env.AssertStatus(start, http.StatusCreated)
	stats, err := env.UserRepo.StorageStats(t.Context(), []uuid.UUID{owner.ID, editor.ID})
	if err != nil || stats[owner.ID].StorageUsed != 3 || stats[editor.ID].StorageUsed != 7 {
		t.Fatalf("usage with abandoned replacement = %+v, %v", stats, err)
	}
	env.AssertStatus(sendStorageRequest(env, fileTTLMultipart(t, base+"/files", ownerToken, "owner.txt", "", nil)), http.StatusCreated)
}

func TestTUSTerminalPublicationFailureReleasesUserQuota(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"name-conflict", http.StatusConflict},
		{"lifetime-cap", http.StatusBadRequest},
		{"project-quota", http.StatusInsufficientStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			owner := env.CreateUser("owner@example.test", "Owner", true)
			token := env.GetToken(owner)
			project := env.CreateProject(owner, "Project", "project")
			other := env.CreateProject(owner, "Other", "other")
			base := "/api/v1/projects/" + project.Slug
			otherBase := "/api/v1/projects/" + other.Slug
			saveWorkspaceSettings(t, env, token, map[string]any{"user_quota_bytes": 8})
			start := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "collision.txt", "ttl_days": "20"}))
			env.AssertStatus(start, http.StatusCreated)
			switch tc.name {
			case "name-conflict":
				env.CreateFile(env.GetRootFolder(project), owner, "collision.txt", []byte("x"))
			case "lifetime-cap":
				saveWorkspaceSettings(t, env, token, map[string]any{"max_ttl_days": 10})
			case "project-quota":
				env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 6}, token), http.StatusOK)
			}
			failed := sendStorageRequest(env, limitTUSPatch(start.Header().Get("Location"), token, 0, "content"))
			env.AssertStatus(failed, tc.status)
			if failed.Header().Get("Upload-Failed") != "true" {
				t.Fatal("publication failure did not signal termination")
			}
			env.AssertStatus(sendStorageRequest(env, fileTTLMultipart(t, otherBase+"/files", token, "fits.txt", "", nil)), http.StatusCreated)
		})
	}
}

func TestTUSReservationExpiresAfterAnHourWithoutProgress(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	token := env.GetToken(owner)
	project := env.CreateProject(owner, "Project", "project")
	base := "/api/v1/projects/" + project.Slug
	saveWorkspaceSettings(t, env, token, map[string]any{"user_quota_bytes": 7})
	start := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "first.txt"}))
	env.AssertStatus(start, http.StatusCreated)
	location := start.Header().Get("Location")
	id := uuid.MustParse(path.Base(location))
	age := func(minutes int) {
		t.Helper()
		if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE incomplete_uploads SET updated_at = now() - make_interval(mins => $2) WHERE id = $1", id, minutes); err != nil {
			t.Fatal(err)
		}
	}
	upload := func() *httptest.ResponseRecorder {
		return sendStorageRequest(env, fileTTLMultipart(t, base+"/files", token, "second.txt", "", nil))
	}

	age(59)
	assertStorageLimitError(t, upload(), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(location, token, 0, "c")), http.StatusNoContent)
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE incomplete_uploads SET updated_at = updated_at - interval '2 minutes' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	assertStorageLimitError(t, upload(), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())

	for _, page := range []struct{ path, usage string }{
		{"/account", "7 B used"},
		{"/admin/users", "7 B of 7 B"},
	} {
		res := workspaceSession(env, page.path, token)
		env.AssertStatus(res, http.StatusOK)
		if !strings.Contains(res.Body.String(), page.usage) {
			t.Errorf("%s is missing active reserved usage %q", page.path, page.usage)
		}
	}

	age(61)
	env.AssertStatus(upload(), http.StatusCreated)
	assertStorageLimitError(t, sendStorageRequest(env, limitTUSPatch(location, token, 1, "ontent")), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
	file := storageTestFile(t, env, env.GetRootFolder(project).ID, "second.txt")
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+file.ID.String(), nil, token), http.StatusNoContent)
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(location, token, 1, "ontent")), http.StatusNoContent)
}

func TestOverQuotaUsersCanShrinkDeleteAndRestoreEmptyFiles(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	token := env.GetToken(owner)
	project := env.CreateProject(owner, "Project", "project")
	base := "/api/v1/projects/" + project.Slug
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "original.txt", []byte("1234567890"))
	empty := env.CreateFile(root, owner, "empty.txt", nil)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+empty.ID.String(), nil, token), http.StatusNoContent)
	saveWorkspaceSettings(t, env, token, map[string]any{"user_quota_bytes": 1, "default_project_quota_bytes": 1, "file_version_limit": 1})

	replace := sendStorageRequest(env, fileTTLMultipart(t, base+"/files", token, file.Name, "", map[string]string{"conflict_policy": "replace"}))
	env.AssertStatus(replace, http.StatusCreated)
	if got := storageTestFile(t, env, root.ID, file.Name).SizeBytes; got != 7 {
		t.Fatalf("replacement size = %d, want 7", got)
	}
	env.AssertStatus(env.Request(http.MethodPost, base+"/trash/"+empty.ID.String()+"/restore", nil, token), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+file.ID.String(), nil, token), http.StatusNoContent)
}

func TestTrashRestoreChargesEachVersionUploader(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"files", "folders"} {
		t.Run(kind, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			editor := env.CreateUser("editor@example.test", "Editor", true)
			owner := env.CreateUser("owner@example.test", "Owner", false)
			token := env.GetToken(editor)
			project := env.CreateProject(owner, "Project", "project")
			base := "/api/v1/projects/" + project.Slug
			root := env.GetRootFolder(project)
			folder := env.CreateFolder(project, owner, "subfolder", &root.ID)
			file := env.CreateFile(folder, owner, "versioned.txt", []byte("first"))
			env.AssertStatus(sendStorageRequest(env, fileTTLMultipart(t, base+"/files", token, file.Name, "", map[string]string{
				"folder_id": folder.ID.String(), "conflict_policy": "replace",
			})), http.StatusCreated)

			id := file.ID
			if kind == "folders" {
				id = folder.ID
			}
			env.AssertStatus(env.Request(http.MethodDelete, base+"/"+kind+"/"+id.String(), nil, token), http.StatusNoContent)
			ownerPath := "/api/v1/users/" + owner.ID.String()
			editorPath := "/api/v1/users/" + editor.ID.String()
			env.AssertStatus(env.Request(http.MethodPatch, ownerPath, map[string]int{"storage_quota_bytes": 5}, token), http.StatusOK)
			env.AssertStatus(env.Request(http.MethodPatch, editorPath, map[string]int{"storage_quota_bytes": 6}, token), http.StatusOK)
			env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 10}, token), http.StatusOK)
			restore := func() *httptest.ResponseRecorder {
				return env.Request(http.MethodPost, base+"/trash/"+id.String()+"/restore", nil, token)
			}
			assertStorageLimitError(t, restore(), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())

			env.AssertStatus(env.Request(http.MethodPatch, editorPath, map[string]int{"storage_quota_bytes": 2}, token), http.StatusOK)
			assertStorageLimitError(t, restore(), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())

			env.AssertStatus(env.Request(http.MethodPatch, editorPath, map[string]int{"storage_quota_bytes": 7}, token), http.StatusOK)
			env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 12}, token), http.StatusOK)
			env.AssertStatus(restore(), http.StatusOK)
			stats, err := env.UserRepo.StorageStats(t.Context(), []uuid.UUID{owner.ID, editor.ID})
			if err != nil || stats[owner.ID].StorageUsed != 5 || stats[editor.ID].StorageUsed != 7 {
				t.Fatalf("uploader usage after restore = %+v, %v", stats, err)
			}
		})
	}
}

func TestResumableUploadReservesProjectQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	editor := env.CreateUser("editor@example.test", "Editor", false)
	token, editorToken := env.GetToken(owner), env.GetToken(editor)
	project := env.CreateProject(owner, "Project", "project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	base := "/api/v1/projects/" + project.Slug
	env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 10}, token), http.StatusOK)

	start := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "first.txt"}))
	env.AssertStatus(start, http.StatusCreated)
	for _, other := range []*http.Request{
		limitTUSStart(base, editorToken, map[string]string{"filename": "second.txt"}),
		fileTTLMultipart(t, base+"/files", editorToken, "third.txt", "", nil),
	} {
		assertStorageLimitError(t, sendStorageRequest(env, other), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	}
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(start.Header().Get("Location"), token, 0, "content")), http.StatusNoContent)
}

func TestWebDAVPutReservesProjectQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	token := env.GetToken(owner)
	project := env.CreateProject(owner, "Project", "project")
	base := "/api/v1/projects/" + project.Slug
	env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 10}, token), http.StatusOK)

	body, client := io.Pipe()
	put := httptest.NewRequest(http.MethodPut, "/dav/"+project.Slug+"/first.txt", body)
	put.ContentLength = int64(len("content"))
	put.SetBasicAuth(owner.Email, workspacePAT(t, env, owner, false))
	done := make(chan *httptest.ResponseRecorder)
	go func() {
		res := sendStorageRequest(env, put)
		_ = body.Close()
		done <- res
	}()
	// The write returns once the server reads the body, after it reserved the space.
	_, writeErr := io.WriteString(client, "c")
	during := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "second.txt"}))
	_, _ = io.WriteString(client, "ontent")
	_ = client.Close()
	env.AssertStatus(<-done, http.StatusCreated)
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	assertStorageLimitError(t, during, http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
}

func TestExpiredReservationReclaimsProjectQuota(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	token := env.GetToken(owner)
	project := env.CreateProject(owner, "Project", "project")
	base := "/api/v1/projects/" + project.Slug
	env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 7}, token), http.StatusOK)
	start := sendStorageRequest(env, limitTUSStart(base, token, map[string]string{"filename": "first.txt"}))
	env.AssertStatus(start, http.StatusCreated)
	location := start.Header().Get("Location")
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE incomplete_uploads SET updated_at = now() - interval '61 minutes' WHERE id = $1", uuid.MustParse(path.Base(location))); err != nil {
		t.Fatal(err)
	}

	env.AssertStatus(sendStorageRequest(env, fileTTLMultipart(t, base+"/files", token, "second.txt", "", nil)), http.StatusCreated)
	assertStorageLimitError(t, sendStorageRequest(env, limitTUSPatch(location, token, 0, "c")),
		http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	file := storageTestFile(t, env, env.GetRootFolder(project).ID, "second.txt")
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+file.ID.String(), nil, token), http.StatusNoContent)
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(location, token, 0, "content")), http.StatusNoContent)
}

func TestReplacementReservesOnlyWhatTheProjectGrows(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	editor := env.CreateUser("editor@example.test", "Editor", false)
	token, editorToken := env.GetToken(owner), env.GetToken(editor)
	project := env.CreateProject(owner, "Project", "project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	base := "/api/v1/projects/" + project.Slug
	saveWorkspaceSettings(t, env, token, map[string]any{"file_version_limit": 1})
	env.AssertStatus(env.Request(http.MethodPatch, base, map[string]int{"storage_quota_bytes": 14}, token), http.StatusOK)
	file := env.CreateFile(env.GetRootFolder(project), owner, "replaced.txt", []byte("content"))

	start := sendStorageRequest(env, limitTUSStart(base, editorToken, map[string]string{
		"filename": file.Name, "conflict_policy": "replace",
		"replace_file_id": file.ID.String(), "expected_revision_id": file.RevisionID.String(),
	}))
	env.AssertStatus(start, http.StatusCreated)
	env.AssertStatus(sendStorageRequest(env, fileTTLMultipart(t, base+"/files", token, "fits.txt", "", nil)), http.StatusCreated)

	location := start.Header().Get("Location")
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE incomplete_uploads SET updated_at = now() - interval '61 minutes' WHERE id = $1", uuid.MustParse(path.Base(location))); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(location, editorToken, 0, "content")), http.StatusNoContent)
}
