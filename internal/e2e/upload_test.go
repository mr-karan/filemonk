package e2e

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestUpload_Success(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "Upload Test", "upload-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)

	content := []byte("Hello, this is a test file content!")
	rr := uploadFile(env, project.Slug, rootFolder.ID.String(), "test.txt", content, token)

	if rr.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	data := uploadedFile(env, project.Slug, token, rr)
	if data["name"] != "test.txt" {
		t.Errorf("Expected filename test.txt, got %v", data["name"])
	}
	if int64(data["size_bytes"].(float64)) != int64(len(content)) {
		t.Errorf("Expected size %d, got %v", len(content), data["size_bytes"])
	}
}

func TestUpload_ToSubfolder(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "Upload Test", "upload-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)
	subFolder := env.CreateFolder(project, user, "Documents", &rootFolder.ID)

	content := []byte("Document content")
	rr := uploadFile(env, project.Slug, subFolder.ID.String(), "report.pdf", content, token)

	if rr.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	data := uploadedFile(env, project.Slug, token, rr)
	if data["folder_id"] != subFolder.ID.String() {
		t.Errorf("Expected folder_id %s, got %v", subFolder.ID, data["folder_id"])
	}
}

func TestUpload_ViewerCannotUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	viewer := env.CreateUser("viewer@test.com", "Viewer", false)
	project := env.CreateProject(owner, "Upload Test", "upload-test")
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)
	rootFolder := env.GetRootFolder(project)
	viewerToken := env.GetToken(viewer)

	rr := uploadFile(env, project.Slug, rootFolder.ID.String(), "test.txt", []byte("content"), viewerToken)

	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403, got %d", rr.Code)
	}
}

func TestUpload_EditorCanUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	editor := env.CreateUser("editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Upload Test", "upload-test")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	rootFolder := env.GetRootFolder(project)
	editorToken := env.GetToken(editor)

	rr := uploadFile(env, project.Slug, rootFolder.ID.String(), "test.txt", []byte("content"), editorToken)

	if rr.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d. Body: %s", rr.Code, rr.Body.String())
	}
}

func TestUpload_NonMemberCannotUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	outsider := env.CreateUser("outsider@test.com", "Outsider", false)
	project := env.CreateProject(owner, "Upload Test", "upload-test")
	rootFolder := env.GetRootFolder(project)
	outsiderToken := env.GetToken(outsider)

	rr := uploadFile(env, project.Slug, rootFolder.ID.String(), "test.txt", []byte("content"), outsiderToken)

	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403, got %d", rr.Code)
	}
}

func TestUpload_InvalidFolder(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "Upload Test", "upload-test")
	token := env.GetToken(user)

	rr := uploadFile(env, project.Slug, "00000000-0000-0000-0000-000000000000", "test.txt", []byte("content"), token)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("Expected 400, got %d", rr.Code)
	}
}

func TestUpload_DuplicateFilename(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "Upload Test", "upload-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)

	rr := uploadFile(env, project.Slug, rootFolder.ID.String(), "duplicate.txt", []byte("first"), token)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("First upload failed: %d", rr.Code)
	}

	rr = uploadFile(env, project.Slug, rootFolder.ID.String(), "duplicate.txt", []byte("second"), token)
	if rr.Code != http.StatusConflict {
		t.Errorf("Expected 409 Conflict for duplicate, got %d", rr.Code)
	}
}

func TestTUSUpload_CreateAndComplete(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "TUS Test", "tus-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)

	content := []byte("This is a TUS upload test file content")
	filename := "tus-file.txt"
	contentType := "text/plain"

	metadata := fmt.Sprintf("filename %s,folder_id %s,content_type %s",
		base64.StdEncoding.EncodeToString([]byte(filename)),
		base64.StdEncoding.EncodeToString([]byte(rootFolder.ID.String())),
		base64.StdEncoding.EncodeToString([]byte(contentType)),
	)

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/projects/%s/upload/", project.Slug), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(len(content)))
	req.Header.Set("Upload-Metadata", metadata)

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("TUS create failed: %d - %s", rr.Code, rr.Body.String())
	}

	location := rr.Header().Get("Location")
	if location == "" {
		t.Fatal("No Location header in TUS create response")
	}

	req = httptest.NewRequest("PATCH", location, bytes.NewReader(content))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(content)))

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("TUS upload failed: %d - %s", rr.Code, rr.Body.String())
	}

	fileID := rr.Header().Get("X-File-Id")
	if fileID == "" {
		t.Error("No X-File-Id header in TUS complete response")
	}
}

func TestTUSUpload_ResumeAfterInterrupt(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "TUS Test", "tus-resume-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)

	chunk1 := []byte("First chunk of data - ")
	chunk2 := []byte("Second chunk of data")
	totalSize := len(chunk1) + len(chunk2)

	filename := "chunked.txt"
	metadata := fmt.Sprintf("filename %s,folder_id %s",
		base64.StdEncoding.EncodeToString([]byte(filename)),
		base64.StdEncoding.EncodeToString([]byte(rootFolder.ID.String())),
	)

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/projects/%s/upload/", project.Slug), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(totalSize))
	req.Header.Set("Upload-Metadata", metadata)

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("TUS create failed: %d", rr.Code)
	}
	location := rr.Header().Get("Location")

	req = httptest.NewRequest("PATCH", location, bytes.NewReader(chunk1))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(chunk1)))

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("First chunk failed: %d", rr.Code)
	}

	req = httptest.NewRequest("HEAD", location, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("HEAD request failed: %d", rr.Code)
	}

	offset := rr.Header().Get("Upload-Offset")
	if offset != strconv.Itoa(len(chunk1)) {
		t.Errorf("Expected offset %d, got %s", len(chunk1), offset)
	}

	req = httptest.NewRequest("PATCH", location, bytes.NewReader(chunk2))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", strconv.Itoa(len(chunk1)))
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(chunk2)))

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("Second chunk failed: %d - %s", rr.Code, rr.Body.String())
	}

	if rr.Header().Get("X-File-Id") == "" {
		t.Error("File not created after complete upload")
	}
}

func TestTUSUpload_CancelUpload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("uploader@test.com", "Uploader", false)
	project := env.CreateProject(user, "TUS Test", "tus-cancel-test")
	token := env.GetToken(user)
	rootFolder := env.GetRootFolder(project)

	filename := "cancel-me.txt"
	metadata := fmt.Sprintf("filename %s,folder_id %s",
		base64.StdEncoding.EncodeToString([]byte(filename)),
		base64.StdEncoding.EncodeToString([]byte(rootFolder.ID.String())),
	)

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/projects/%s/upload/", project.Slug), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", "1000")
	req.Header.Set("Upload-Metadata", metadata)

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("TUS create failed: %d", rr.Code)
	}
	location := rr.Header().Get("Location")

	req = httptest.NewRequest("DELETE", location, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("Cancel failed: %d", rr.Code)
	}

	req = httptest.NewRequest("HEAD", location, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Errorf("Upload should be gone after cancel, got %d", rr.Code)
	}
}

// uploadFile puts one file in through the TUS path — create, then a single
// PATCH carrying the whole body — and returns the recorder for whichever step
// decided the outcome.
//
// It drives TUS because that is the only upload route the server mounts. These
// tests used to POST to /files/upload, a handler that existed solely because
// they called it, so every permission and conflict case below was being proved
// against code no client could reach.
//
// On success the recorder is the PATCH: 204, with the new file's id in
// X-File-Id. A rejection at create — permissions, an unknown folder — returns
// that recorder instead, so the status is the one the caller actually got.
func uploadFile(env *testutil.TestEnv, projectSlug, folderID, filename string, content []byte, token string) *httptest.ResponseRecorder {
	metadata := fmt.Sprintf("filename %s,folder_id %s",
		base64.StdEncoding.EncodeToString([]byte(filename)),
		base64.StdEncoding.EncodeToString([]byte(folderID)),
	)

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/projects/%s/upload/", projectSlug), nil)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(len(content)))
	req.Header.Set("Upload-Metadata", metadata)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rr := httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		return rr
	}

	location := rr.Header().Get("Location")
	if location == "" {
		env.T.Fatalf("TUS create returned %d with no Location header", rr.Code)
	}

	req = httptest.NewRequest("PATCH", location, bytes.NewReader(content))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(content)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rr = httptest.NewRecorder()
	env.Router.ServeHTTP(rr, req)
	return rr
}

// uploadedFile fetches the file a successful uploadFile produced, so a test can
// assert on what was stored. TUS answers a completed upload with 204 and no
// body, unlike the form post this replaced.
func uploadedFile(env *testutil.TestEnv, projectSlug, token string, rr *httptest.ResponseRecorder) map[string]interface{} {
	env.T.Helper()

	fileID := rr.Header().Get("X-File-Id")
	if fileID == "" {
		env.T.Fatalf("upload returned %d with no X-File-Id header. Body: %s", rr.Code, rr.Body.String())
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", projectSlug, fileID), nil)
	req.Header.Set("Authorization", "Bearer "+token)

	got := httptest.NewRecorder()
	env.Router.ServeHTTP(got, req)
	if got.Code != http.StatusOK {
		env.T.Fatalf("failed to read back uploaded file: %d - %s", got.Code, got.Body.String())
	}

	return env.ParseResponse(got)["data"].(map[string]interface{})
}
