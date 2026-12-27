package e2e

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestProjectMultipartUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("multipart@test.com", "Editor", false)
	project := env.CreateProject(owner, "Multipart", "multipart")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Reports", &root.ID)
	viewer := env.CreateUser("viewer-multipart@test.com", "Viewer", false)
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)
	_, token, err := env.PATRepo.Create(t.Context(), owner.ID, "script", nil, model.PATScope{ProjectID: &project.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}

	endpoint := "/api/v1/projects/" + project.Slug + "/files"
	upload := func(token, folderID, name, policy, content string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		for key, value := range map[string]string{"folder_id": folderID, "conflict_policy": policy} {
			if err := writer.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		if name != "" {
			part, err := writer.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, endpoint, &body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		response := httptest.NewRecorder()
		env.Router.ServeHTTP(response, req)
		return response
	}
	createdFile := func(response *httptest.ResponseRecorder) model.File {
		t.Helper()
		env.AssertStatus(response, http.StatusCreated)
		var result struct{ Data model.File }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data
	}
	folderID := folder.ID.String()
	original := createdFile(upload(token, folderID, "report.tar.gz", "", "original"))
	if original.FolderID != folder.ID || original.Name != "report.tar.gz" || original.RevisionID == uuid.Nil {
		t.Fatalf("wrong uploaded file: %+v", original)
	}
	read := env.Request(http.MethodGet, endpoint+"/"+original.ID.String()+"/download", nil, token)
	env.AssertStatus(read, http.StatusOK)
	if read.Body.String() != "original" {
		t.Fatalf("downloaded content = %q", read.Body.String())
	}
	rootFile := createdFile(upload(token, "", "root.txt", "", "root"))
	if rootFile.FolderID != root.ID {
		t.Fatalf("file posted without folder_id went to %s", rootFile.FolderID)
	}
	for _, conflict := range []struct{ policy, code string }{
		{"", "filename_conflict"},
		{"skip", "upload_skipped"},
	} {
		response := upload(token, folderID, original.Name, conflict.policy, "new")
		env.AssertStatus(response, http.StatusConflict)
		if got := response.Header().Get("Upload-Conflict"); got != conflict.code {
			t.Errorf("policy %q: Upload-Conflict = %q, want %q", conflict.policy, got, conflict.code)
		}
	}
	kept := createdFile(upload(token, folderID, original.Name, "keep_both", "kept"))
	if kept.ID == original.ID || kept.Name != "report (1).tar.gz" {
		t.Fatalf("wrong keep-both result: %+v", kept)
	}
	replaced := createdFile(upload(token, folderID, original.Name, "replace", "replacement"))
	if replaced.ID != original.ID || replaced.RevisionID == original.RevisionID {
		t.Fatalf("replace did not create a new revision for the original file: %+v", replaced)
	}
	oldRevision := env.Request(http.MethodGet, endpoint+"/"+original.ID.String()+"/revisions/"+original.RevisionID.String()+"/download", nil, token)
	env.AssertStatus(oldRevision, http.StatusOK)
	if oldRevision.Body.String() != "original" {
		t.Fatalf("retained revision content = %q", oldRevision.Body.String())
	}

	other := env.CreateProject(owner, "Other", "multipart-other")
	env.AssertStatus(upload(token, env.GetRootFolder(other).ID.String(), "wrong.txt", "", "wrong"), http.StatusNotFound)
	_, readOnly, err := env.PATRepo.Create(t.Context(), owner.ID, "read only", nil, model.PATScope{ProjectID: &project.ID, ReadOnly: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, otherProject, err := env.PATRepo.Create(t.Context(), owner.ID, "other project", nil, model.PATScope{ProjectID: &other.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(upload(readOnly, folderID, "read-only.txt", "", "denied"), http.StatusForbidden)
	env.AssertStatus(upload(otherProject, folderID, "cross-project.txt", "", "denied"), http.StatusForbidden)
	env.AssertStatus(upload(env.GetToken(viewer), folderID, "denied.txt", "", "denied"), http.StatusForbidden)
	env.AssertStatus(upload(token, folderID, "invalid.txt", "invalid", "invalid"), http.StatusBadRequest)
	env.AssertStatus(upload(token, folderID, "", "", ""), http.StatusBadRequest)

	settings := env.Settings.Get()
	settings.MaxFileSizeBytes = 6 << 20
	if err := env.Settings.Save(t.Context(), settings, owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	env.AssertStatus(upload(token, folderID, "oversize.txt", "", strings.Repeat("x", 8<<20)), http.StatusRequestEntityTooLarge)
}

func TestReadOnlyPATCannotAccessTUS(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("tus-pat@test.com", "Owner", false)
	project := env.CreateProject(owner, "TUS PAT", "tus-pat")
	root := env.GetRootFolder(project)
	upload := &model.IncompleteUpload{
		ProjectID: project.ID, FolderID: root.ID, Filename: "ready.txt",
		StorageKey: "tus-pat/ready.txt", UploadedBy: owner.ID,
	}
	if err := env.UploadRepo.Create(t.Context(), upload, env.Settings.Get().FileVersionLimit); err != nil {
		t.Fatal(err)
	}
	_, readOnly, err := env.PATRepo.Create(t.Context(), owner.ID, "read only", nil, model.PATScope{ProjectID: &project.ID, ReadOnly: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, writer, err := env.PATRepo.Create(t.Context(), owner.ID, "writer", nil, model.PATScope{ProjectID: &project.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}

	endpoint := "/api/v1/projects/" + project.Slug + "/upload/"
	location := endpoint + upload.ID.String()
	request := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}
	env.AssertStatus(request(http.MethodOptions, endpoint, readOnly), http.StatusForbidden)
	env.AssertStatus(request(http.MethodHead, location, readOnly), http.StatusForbidden)
	files, err := env.Tree.ListByFolder(t.Context(), root.ID)
	if err != nil || len(files) != 0 {
		t.Fatalf("read-only HEAD published a file: got %d files, err=%v", len(files), err)
	}

	published := request(http.MethodHead, location, writer)
	env.AssertStatus(published, http.StatusOK)
	if published.Header().Get("X-File-Id") == "" {
		t.Fatal("writable HEAD did not publish the fully staged upload")
	}
}
