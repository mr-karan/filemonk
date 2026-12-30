package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type pathFixture struct {
	*testutil.TestEnv
	owner   *model.User
	project *model.Project
	token   string
	api     string
}

func newPathFixture(t *testing.T) *pathFixture {
	t.Helper()
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("paths@test.com", "Owner", true)
	project := env.CreateProject(owner, "Paths", "paths")
	return &pathFixture{TestEnv: env, owner: owner, project: project, token: env.GetToken(owner), api: "/api/v1/projects/paths"}
}

// field is a form field. A name with a leading @ is a file part.
type field struct{ name, value string }

func formRequest(t *testing.T, path, token string, fields ...field) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, f := range fields {
		var part io.Writer
		var err error
		if name, isFile := strings.CutPrefix(f.name, "@"); isFile {
			part, err = form.CreateFormFile(name, "report.txt")
		} else {
			part, err = form.CreateFormField(f.name)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, f.value); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func (f *pathFixture) do(req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	f.Router.ServeHTTP(rr, req)
	return rr
}

func (f *pathFixture) upload(t *testing.T, content string, fields ...field) *httptest.ResponseRecorder {
	t.Helper()
	return f.do(formRequest(t, f.api+"/files", f.token, append(fields, field{"@file", content})...))
}

func (f *pathFixture) folderPaths(t *testing.T) []string {
	t.Helper()
	rows, err := f.DB.Pool.Query(t.Context(), `SELECT path FROM folders WHERE project_id = $1 AND deleted_at IS NULL ORDER BY path`, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return paths
}

type fileWithPath struct {
	model.File
	Path string `json:"path"`
}

func uploaded(t *testing.T, rr *httptest.ResponseRecorder) fileWithPath {
	t.Helper()
	return decodeData[fileWithPath](t, rr, http.StatusCreated)
}

func assertFailure(t *testing.T, rr *httptest.ResponseRecorder, status int, errorType, mentions string) {
	t.Helper()
	var failure struct {
		Status    string `json:"status"`
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &failure); err != nil {
		t.Fatalf("status %d, body %q: %v", rr.Code, rr.Body.String(), err)
	}
	if rr.Code != status || failure.Status != "error" || failure.ErrorType != errorType || !strings.Contains(failure.Message, mentions) {
		t.Errorf("got %d %s, want %d %s that mentions %q", rr.Code, rr.Body.String(), status, errorType, mentions)
	}
}

func TestUploadByFolderPath(t *testing.T) {
	f := newPathFixture(t)
	root := f.GetRootFolder(f.project)
	reports := f.CreateFolder(f.project, f.owner, "Reports", &root.ID)

	for _, path := range []string{"Reports", "/Reports", "Reports/", "/Reports/"} {
		file := uploaded(t, f.upload(t, path, field{"folder_path", path}, field{"conflict_policy", "keep_both"}))
		if file.FolderID != reports.ID || file.Path != "/Reports/"+file.Name {
			t.Errorf("folder_path %q put the file at %q in %s", path, file.Path, file.FolderID)
		}
	}
	if file := uploaded(t, f.upload(t, "root", field{"folder_path", "/"})); file.FolderID != root.ID || file.Path != "/report.txt" {
		t.Errorf("folder_path / put the file at %q", file.Path)
	}

	assertFailure(t, f.upload(t, "x", field{"folder_path", "Reports/2026"}), http.StatusNotFound, "folder_not_found", "/Reports/2026")
	for _, path := range []string{"", "//", "Reports//2026", "../Reports", "Reports/.", `Reports\2026`, strings.Repeat("a", 256)} {
		assertFailure(t, f.upload(t, "x", field{"folder_path", path}, field{"create_parents", "true"}), http.StatusBadRequest, "invalid_path", "")
	}
	assertFailure(t, f.upload(t, "x", field{"folder_path", "/"}, field{"folder_id", root.ID.String()}), http.StatusBadRequest, "conflicting_parameters", "not both")
	assertFailure(t, f.upload(t, "x", field{"create_parents", "true"}), http.StatusBadRequest, "conflicting_parameters", "folder_path")
	assertFailure(t, f.upload(t, "x", field{"folder_path", "New"}, field{"create_parents", "yes"}), http.StatusBadRequest, "invalid_request", "create_parents")
	if got := f.folderPaths(t); len(got) != 2 {
		t.Errorf("refused uploads left folders behind: %v", got)
	}
}

func TestUploadCreatesParents(t *testing.T) {
	f := newPathFixture(t)
	file := uploaded(t, f.upload(t, "a", field{"folder_path", "Reports/2026/Q1"}, field{"create_parents", "true"}))
	if file.Path != "/Reports/2026/Q1/report.txt" {
		t.Errorf("uploaded to %q", file.Path)
	}
	if got := strings.Join(f.folderPaths(t), " "); got != "/ /Reports /Reports/2026 /Reports/2026/Q1" {
		t.Errorf("folders = %s", got)
	}

	assertFailure(t, f.upload(t, "b", field{"folder_path", "Reports/2026/Q1/report.txt/deep"}, field{"create_parents", "true"}),
		http.StatusConflict, "not_a_folder", "/Reports/2026/Q1/report.txt")
	deep := "Deep" + strings.Repeat("/d", 20)
	assertFailure(t, f.upload(t, "b", field{"folder_path", deep}, field{"create_parents", "true"}), http.StatusBadRequest, "invalid_path", "20")

	settings := f.Settings.Get()
	settings.AllowedFileExtensions = []string{".pdf"}
	if err := f.Settings.Save(t.Context(), settings, f.owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	assertFailure(t, f.upload(t, "b", field{"folder_path", "Refused"}, field{"create_parents", "true"}), http.StatusUnsupportedMediaType, "file_type_not_allowed", "")
	if got := f.folderPaths(t); len(got) != 4 {
		t.Errorf("refused uploads left folders behind: %v", got)
	}
}

func TestRefusedUploadLeavesNoFolders(t *testing.T) {
	f := newPathFixture(t)
	newFolder := []field{{"folder_path", "New/2026"}, {"create_parents", "true"}}
	refused := func(name string, status int, errorType, content string, extra ...field) {
		t.Helper()
		assertFailure(t, f.upload(t, content, append(extra, newFolder...)...), status, errorType, "")
		if got := f.folderPaths(t); len(got) != 1 {
			t.Errorf("%s left folders behind: %v", name, got)
		}
	}
	refused("a stale revision", http.StatusConflict, "revision_conflict", "x",
		field{"conflict_policy", "replace"}, field{"expected_revision_id", uuid.NewString()})
	if _, err := f.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes = 10 WHERE id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}
	refused("a full project", http.StatusInsufficientStorage, "project_quota_exceeded", strings.Repeat("x", 100))
	if file := uploaded(t, f.upload(t, "x", append(newFolder, field{"conflict_policy", "replace"})...)); file.Path != "/New/2026/report.txt" {
		t.Errorf("a replacement without a file to replace went to %q", file.Path)
	}
}

func TestUploadLifetimeFieldsAreStrict(t *testing.T) {
	f := newPathFixture(t)
	assertFailure(t, f.upload(t, "x", field{"clear_ttl", "True"}), http.StatusBadRequest, "invalid_request", "clear_ttl")
	assertFailure(t, f.upload(t, "x", field{"clear_ttl", "true"}, field{"ttl_days", "5"}), http.StatusBadRequest, "conflicting_parameters", "not both")
}

func TestMissingFolderIsOneError(t *testing.T) {
	f := newPathFixture(t)
	missing := uuid.NewString()
	file := uploaded(t, f.upload(t, "x"))
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"upload by ID":     f.upload(t, "x", field{"folder_id", missing}),
		"upload by path":   f.upload(t, "x", field{"folder_path", "Missing"}),
		"create by parent": f.Request(http.MethodPost, f.api+"/folders", map[string]any{"name": "a", "parent_id": missing}, f.token),
		"create by path":   f.Request(http.MethodPost, f.api+"/folders", map[string]any{"path": "Missing/a"}, f.token),
		"move a file":      f.Request(http.MethodPatch, f.api+"/files/"+file.ID.String()+"/move", map[string]any{"folder_id": missing}, f.token),
		"read":             f.Request(http.MethodGet, f.api+"/folders/"+missing, nil, f.token),
	} {
		t.Run(name, func(t *testing.T) { assertFailure(t, rr, http.StatusNotFound, "folder_not_found", "folder not found") })
	}
	assertFailure(t, f.upload(t, "x", field{"folder_path", "report.txt"}), http.StatusConflict, "not_a_folder", "/report.txt")
}

func TestConcurrentUploadsShareNewParents(t *testing.T) {
	f := newPathFixture(t)
	const uploads = 6
	requests := make([]*http.Request, uploads)
	for i := range requests {
		requests[i] = formRequest(t, f.api+"/files", f.token, field{"folder_path", "A/B/C"}, field{"create_parents", "true"},
			field{"conflict_policy", "keep_both"}, field{"@file", "content"})
	}
	responses := make([]*httptest.ResponseRecorder, uploads)
	var wg sync.WaitGroup
	for i, req := range requests {
		wg.Go(func() { responses[i] = f.do(req) })
	}
	wg.Wait()
	for _, rr := range responses {
		f.AssertStatus(rr, http.StatusCreated)
	}
	if got := strings.Join(f.folderPaths(t), " "); got != "/ /A /A/B /A/B/C" {
		t.Errorf("folders = %s", got)
	}
}

func TestCreatingParentsNeedsFolderCreate(t *testing.T) {
	f := newPathFixture(t)
	role := createRole(t, f.TestEnv, f.token, map[string]any{
		"slug": "file-uploader", "display_name": "File uploader", "scope": "project",
		"permissions": []string{"project.read", "folder.read", "file.read", "file.upload"},
	})
	member := f.CreateUser("no-folders@test.com", "Member", false)
	f.AssertStatus(f.Request(http.MethodPost, f.api+"/members", map[string]any{"email": member.Email, "role_id": role.ID}, f.token), http.StatusCreated)
	f.token = f.GetToken(member)

	f.AssertStatus(f.upload(t, "a", field{"folder_path", "/"}), http.StatusCreated)
	assertFailure(t, f.upload(t, "a", field{"folder_path", "New"}, field{"create_parents", "true"}), http.StatusForbidden, "forbidden", "")
	if got := f.folderPaths(t); len(got) != 1 {
		t.Errorf("created %v without folder.create", got)
	}
}

func TestUploadFormIsStrict(t *testing.T) {
	f := newPathFixture(t)
	root := f.GetRootFolder(f.project)
	folder := f.CreateFolder(f.project, f.owner, "Inbox", &root.ID)
	file := field{"@file", "content"}
	for name, target := range map[string]struct{ path, token string }{
		"project":     {f.api + "/files", f.token},
		"upload link": {uploadLinkPath(t, f.TestEnv, f.owner, f.project, folder), ""},
	} {
		t.Run(name, func(t *testing.T) {
			send := func(fields ...field) *httptest.ResponseRecorder {
				return f.do(formRequest(t, target.path, target.token, fields...))
			}
			assertFailure(t, send(field{"folder", "Inbox"}, file), http.StatusBadRequest, "unknown_field", "folder")
			assertFailure(t, send(field{"@attachment", "x"}, file), http.StatusBadRequest, "unknown_field", "attachment")
			assertFailure(t, send(file, file), http.StatusBadRequest, "invalid_request", "one file")
			assertFailure(t, send(field{"file", "report.txt"}), http.StatusBadRequest, "invalid_request", "file=@")
		})
	}
	assertFailure(t, f.upload(t, "x", field{"ttl_days", "1"}, field{"ttl_days", "2"}), http.StatusBadRequest, "invalid_request", "ttl_days")
	assertFailure(t, f.upload(t, "x", field{"@folder_path", "Inbox"}), http.StatusBadRequest, "invalid_request", "folder_path as text")
}

func TestReplaceUploadChecksTheRevision(t *testing.T) {
	f := newPathFixture(t)
	first := uploaded(t, f.upload(t, "one"))
	replace := func(content string, extra ...field) *httptest.ResponseRecorder {
		t.Helper()
		return f.upload(t, content, append(extra, field{"conflict_policy", "replace"})...)
	}
	expect := func(id uuid.UUID) field { return field{"expected_revision_id", id.String()} }

	second := uploaded(t, replace("two", expect(first.RevisionID), field{"folder_path", "/"}))
	if second.ID != first.ID || second.RevisionID == first.RevisionID {
		t.Fatalf("replacement = %+v, want a new revision of %s", second.File, first.ID)
	}
	assertFailure(t, replace("three", expect(first.RevisionID)), http.StatusConflict, "revision_conflict", "")
	assertFailure(t, f.upload(t, "three", expect(second.RevisionID)), http.StatusBadRequest, "conflicting_parameters", "replace")

	f.AssertStatus(f.Request(http.MethodDelete, f.api+"/files/"+first.ID.String(), nil, f.token), http.StatusNoContent)
	assertFailure(t, replace("three", expect(second.RevisionID)), http.StatusConflict, "revision_conflict", "")
}

func TestReplaceWithTheSameContentKeepsTheVersion(t *testing.T) {
	f := newPathFixture(t)
	replace := func(content string, extra ...field) fileWithPath {
		t.Helper()
		return uploaded(t, f.upload(t, content, append(extra, field{"conflict_policy", "replace"})...))
	}
	first := replace("same")
	repeated := f.upload(t, "same", field{"conflict_policy", "replace"})
	if again := decodeData[fileWithPath](t, repeated, http.StatusOK); again.RevisionID != first.RevisionID || again.Path != "/report.txt" {
		t.Errorf("the same content gave revision %s at %q, want %s", again.RevisionID, again.Path, first.RevisionID)
	}

	var key string
	if err := f.DB.Pool.QueryRow(t.Context(), `SELECT storage_key FROM files WHERE id = $1`, first.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	backend := f.StorageManager.GetBackendForProject(f.project)
	if err := backend.Put(t.Context(), key, strings.NewReader("s4me"), 4, "text/plain"); err != nil {
		t.Fatal(err)
	}
	repaired := replace("same")
	if repaired.RevisionID == first.RevisionID {
		t.Error("the upload did not repair a damaged object")
	}

	if _, err := f.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes = 13 WHERE id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}
	f.AssertStatus(f.upload(t, "same", field{"conflict_policy", "replace"}), http.StatusOK)
	settings := f.Settings.Get()
	settings.MaxTTLDays = 30
	if err := f.Settings.Save(t.Context(), settings, f.owner.ID, nil); err != nil {
		t.Fatal(err)
	}
	shorter := replace("same", field{"ttl_days", "1"})
	if shorter.RevisionID == repaired.RevisionID || shorter.ExpiresAt == nil {
		t.Errorf("an upload with a shorter lifetime kept revision %s with expiry %v", shorter.RevisionID, shorter.ExpiresAt)
	}
}

func TestCreateFolderByPath(t *testing.T) {
	f := newPathFixture(t)
	create := func(body map[string]any) *httptest.ResponseRecorder {
		return f.Request(http.MethodPost, f.api+"/folders", body, f.token)
	}
	assertFailure(t, create(map[string]any{"path": "Reports/2026"}), http.StatusNotFound, "folder_not_found", "/Reports ")
	created := decodeData[model.Folder](t, create(map[string]any{"path": "Reports/2026", "create_parents": true}), http.StatusCreated)
	if created.Path != "/Reports/2026" {
		t.Errorf("created %q", created.Path)
	}
	if again := decodeData[model.Folder](t, create(map[string]any{"path": "/Reports/2026/", "create_parents": true}), http.StatusOK); again.ID != created.ID {
		t.Errorf("got folder %s, want the existing %s", again.ID, created.ID)
	}
	assertFailure(t, create(map[string]any{"path": "Reports/2026"}), http.StatusConflict, "filename_conflict", "")
	assertFailure(t, create(map[string]any{"path": "Reports/2026", "create_parents": true, "default_ttl_days": 7}), http.StatusConflict, "filename_conflict", "")
	assertFailure(t, create(map[string]any{"path": "Other/x", "create_parents": true, "default_ttl_days": 0}), http.StatusBadRequest, "invalid_ttl", "")
	assertFailure(t, create(map[string]any{"path": "/"}), http.StatusBadRequest, "invalid_path", "")
	assertFailure(t, create(map[string]any{"path": "a", "name": "b"}), http.StatusBadRequest, "conflicting_parameters", "not both")
	assertFailure(t, create(map[string]any{"name": "b", "create_parents": true}), http.StatusBadRequest, "conflicting_parameters", "path")
	f.AssertStatus(f.upload(t, "x", field{"folder_path", "Reports"}), http.StatusCreated)
	assertFailure(t, create(map[string]any{"path": "Reports/report.txt", "create_parents": true}), http.StatusConflict, "not_a_folder", "/Reports/report.txt")
	if got := strings.Join(f.folderPaths(t), " "); got != "/ /Reports /Reports/2026" {
		t.Errorf("folders = %s", got)
	}
}

func TestFileResponsesHaveThePath(t *testing.T) {
	f := newPathFixture(t)
	file := uploaded(t, f.upload(t, "x", field{"folder_path", "Reports"}, field{"create_parents", "true"}))
	url := f.api + "/files/" + file.ID.String()

	if got := decodeData[fileWithPath](t, f.Request(http.MethodGet, url, nil, f.token), http.StatusOK); got.Path != "/Reports/report.txt" {
		t.Errorf("file path = %q", got.Path)
	}
	type listing struct{ Files []fileWithPath }
	for _, list := range []string{"/folders/" + file.FolderID.String(), "/search?q=report"} {
		got := decodeData[listing](t, f.Request(http.MethodGet, f.api+list, nil, f.token), http.StatusOK)
		if len(got.Files) != 1 || got.Files[0].Path != "/Reports/report.txt" {
			t.Errorf("%s files = %+v", list, got.Files)
		}
	}
	moved := f.Request(http.MethodPatch, url+"/move", map[string]any{"folder_id": f.GetRootFolder(f.project).ID}, f.token)
	if got := decodeData[fileWithPath](t, moved, http.StatusOK); got.Path != "/report.txt" {
		t.Errorf("moved file path = %q", got.Path)
	}
}

func TestSharedListingsOmitFilePaths(t *testing.T) {
	f := newPathFixture(t)
	file := uploaded(t, f.upload(t, "x", field{"folder_path", "Clients/Shared"}, field{"create_parents", "true"}))
	guest := f.CreateUser("guest@test.com", "Guest", false)
	f.AssertStatus(f.Request(http.MethodPost, f.api+"/shares", map[string]any{
		"resource_type": "folder", "resource_id": file.FolderID, "role": "viewer",
		"subjects": []map[string]any{{"type": "user", "id": guest.ID}},
	}, f.token), http.StatusCreated)
	link := decodeData[model.ShareLink](t, f.Request(http.MethodPost, f.api+"/share-links", map[string]any{
		"resource_type": "folder", "resource_id": file.FolderID,
	}, f.token), http.StatusCreated)

	for url, token := range map[string]string{
		"/api/v1/shared/folders/" + file.FolderID.String(): f.GetToken(guest),
		"/api/v1/s/" + link.Token + "/contents":            "",
	} {
		got := decodeData[struct{ Files []fileWithPath }](t, f.Request(http.MethodGet, url, nil, token), http.StatusOK)
		if len(got.Files) != 1 || got.Files[0].ID != file.ID || got.Files[0].Path != "" {
			t.Errorf("%s files = %+v", url, got.Files)
		}
	}
}
