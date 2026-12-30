package e2e

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func at(path string) string { return "?path=" + url.QueryEscape(path) }

func (f *pathFixture) put(t *testing.T, folder, content string) fileWithPath {
	t.Helper()
	return uploaded(t, f.upload(t, content, field{"folder_path", folder}, field{"create_parents", "true"}))
}

func TestFileByPath(t *testing.T) {
	f := newPathFixture(t)
	file := f.put(t, "Reports/2026", "hello")
	f.CreateFolder(f.project, f.owner, "Archive", &f.GetRootFolder(f.project).ID)
	files := f.api + "/files"

	got := decodeData[fileWithPath](t, f.Request(http.MethodGet, files+at("Reports/2026/report.txt"), nil, f.token), http.StatusOK)
	if got.ID != file.ID || got.Path != "/Reports/2026/report.txt" {
		t.Errorf("file = %+v", got)
	}
	if res := f.Request(http.MethodGet, files+"/download"+at("/Reports/2026/report.txt"), nil, f.token); res.Code != http.StatusOK || res.Body.String() != "hello" {
		t.Errorf("download = %d %q", res.Code, res.Body)
	}
	moved := decodeData[fileWithPath](t, f.Request(http.MethodPatch, files+at("Reports/2026/report.txt"),
		map[string]any{"folder_path": "Archive", "name": "old.txt"}, f.token), http.StatusOK)
	if moved.ID != file.ID || moved.Path != "/Archive/old.txt" {
		t.Errorf("moved file = %+v", moved)
	}

	for name, tc := range map[string]struct {
		query, errorType, mentions string
		status                     int
	}{
		"missing file":      {at("Archive/none.txt"), "file_not_found", "/Archive/none.txt", http.StatusNotFound},
		"missing folder":    {at("None/old.txt"), "file_not_found", "/None/old.txt", http.StatusNotFound},
		"folder":            {at("Archive"), "not_a_file", "is a folder", http.StatusConflict},
		"file with a slash": {at("Archive/old.txt/"), "not_a_folder", "/Archive/old.txt", http.StatusConflict},
		"no path":           {"", "invalid_request", "send one path", http.StatusBadRequest},
		"two paths":         {at("Archive/old.txt") + "&path=Reports", "invalid_request", "send one path", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			assertFailure(t, f.Request(http.MethodGet, files+tc.query, nil, f.token), tc.status, tc.errorType, tc.mentions)
			assertFailure(t, f.Request(http.MethodGet, files+"/download"+tc.query, nil, f.token), tc.status, tc.errorType, tc.mentions)
			assertFailure(t, f.Request(http.MethodPatch, files+tc.query, map[string]any{"name": "x"}, f.token), tc.status, tc.errorType, tc.mentions)
			assertFailure(t, f.Request(http.MethodDelete, files+tc.query, nil, f.token), tc.status, tc.errorType, tc.mentions)
		})
	}

	f.AssertStatus(f.Request(http.MethodDelete, files+at("Archive/old.txt"), nil, f.token), http.StatusNoContent)
	assertFailure(t, f.Request(http.MethodGet, files+at("Archive/old.txt"), nil, f.token), http.StatusNotFound, "file_not_found", "/Archive/old.txt")
}

func TestFolderByPath(t *testing.T) {
	f := newPathFixture(t)
	f.put(t, "Reports/2026/Q1", "hello")
	folders := f.api + "/folders"

	listed := decodeData[struct {
		model.Folder
		Folders []model.Folder
	}](t, f.Request(http.MethodGet, folders+at("Reports"), nil, f.token), http.StatusOK)
	if listed.Path != "/Reports" || len(listed.Folders) != 1 || listed.Folders[0].Path != "/Reports/2026" {
		t.Errorf("listing = %+v", listed)
	}
	assertFailure(t, f.Request(http.MethodGet, folders+at("Reports/None"), nil, f.token), http.StatusNotFound, "folder_not_found", "/Reports/None")

	level := decodeData[[]model.Folder](t, f.Request(http.MethodGet, folders+"/tree?parent_path=Reports", nil, f.token), http.StatusOK)
	if !slices.ContainsFunc(level, func(folder model.Folder) bool { return folder.Path == "/Reports/2026" }) {
		t.Errorf("tree = %+v", level)
	}

	moved := decodeData[model.Folder](t, f.Request(http.MethodPatch, folders+at("Reports/2026/Q1"),
		map[string]any{"parent_path": "/", "name": "First quarter", "default_ttl_days": 30}, f.token), http.StatusOK)
	if moved.Path != "/First quarter" || moved.DefaultTTLDays == nil || *moved.DefaultTTLDays != 30 {
		t.Errorf("moved folder = %+v", moved)
	}
	assertFailure(t, f.Request(http.MethodPatch, folders+at("Reports"), map[string]any{"parent_path": "None"}, f.token),
		http.StatusNotFound, "folder_not_found", "/None")

	assertFailure(t, f.Request(http.MethodDelete, folders, nil, f.token), http.StatusBadRequest, "invalid_request", "send one path")
	f.AssertStatus(f.Request(http.MethodDelete, folders+at("Reports"), nil, f.token), http.StatusNoContent)
	if got := f.folderPaths(t); !slices.Equal(got, []string{"/", "/First quarter"}) {
		t.Errorf("folders left = %q", got)
	}
	assertFailure(t, f.Request(http.MethodDelete, folders+at("/"), nil, f.token), http.StatusForbidden, "root_folder", "root")
}

// A path names what is there now. If another request moves it first, changing
// the entry would act on something the caller did not name.
func TestChangeByPathRefusesAMovedEntry(t *testing.T) {
	f := newPathFixture(t)
	other := f.CreateFolder(f.project, f.owner, "Other", &f.GetRootFolder(f.project).ID)

	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		for _, kind := range []string{"files", "folders"} {
			t.Run(method+" "+kind, func(t *testing.T) {
				file := f.put(t, method+kind, "x")
				path, body := "/"+method+kind, map[string]any{"name": "changed"}
				if kind == "files" {
					path += "/report.txt"
				}
				if method == http.MethodDelete {
					body = nil
				}
				res := requestDuringEntryMutation(t, f.TestEnv, f.project.ID, func() *httptest.ResponseRecorder {
					return f.Request(method, f.api+"/"+kind+at(path), body, f.token)
				}, func(tx pgx.Tx) {
					query, id := `UPDATE files SET folder_id = $2, name = $1::text || '.txt' WHERE id = $3`, file.ID
					args := []any{method, other.ID, id}
					if kind == "folders" {
						query, args = `UPDATE folders SET name = name || '-moved', path = path || '-moved' WHERE id = $1`, []any{file.FolderID}
					}
					if _, err := tx.Exec(t.Context(), query, args...); err != nil {
						t.Fatal(err)
					}
				})
				want, where := "revision_conflict", "/Other/"+method+".txt"
				if kind == "folders" {
					want, where = "folder_moved", path+"-moved/report.txt"
				}
				assertFailure(t, res, http.StatusConflict, want, "")
				f.AssertStatus(f.Request(http.MethodGet, f.api+"/files"+at(where), nil, f.token), http.StatusOK)
			})
		}
	}
}

// The destination of a move is also named by path.
func TestMoveByPathRefusesAMovedDestination(t *testing.T) {
	f := newPathFixture(t)
	for kind, field := range map[string]string{"files": "folder_path", "folders": "parent_path"} {
		t.Run(kind, func(t *testing.T) {
			f.put(t, "Private "+kind, "x")
			destination := f.CreateFolder(f.project, f.owner, "Archive "+kind, &f.GetRootFolder(f.project).ID)
			source := "Private " + kind
			if kind == "files" {
				source += "/report.txt"
			}
			res := requestDuringEntryMutation(t, f.TestEnv, f.project.ID, func() *httptest.ResponseRecorder {
				return f.Request(http.MethodPatch, f.api+"/"+kind+at(source), map[string]any{field: destination.Name}, f.token)
			}, func(tx pgx.Tx) {
				if _, err := tx.Exec(t.Context(), `UPDATE folders SET name = 'Public ' || name, path = '/Public ' || name WHERE id = $1`, destination.ID); err != nil {
					t.Fatal(err)
				}
			})
			assertFailure(t, res, http.StatusConflict, "folder_moved", "moved")
			f.AssertStatus(f.Request(http.MethodGet, f.api+"/"+kind+at(source), nil, f.token), http.StatusOK)
		})
	}
}

// member returns the token of someone whose role has only these permissions.
func (f *pathFixture) member(t *testing.T, slug string, permissions ...string) string {
	t.Helper()
	user := f.CreateUser(slug+"@test.com", slug, false)
	role := createRole(t, f.TestEnv, f.token, map[string]any{
		"slug": slug, "scope": "project", "display_name": slug, "permissions": append(permissions, "project.read"),
	})
	f.AssertStatus(f.Request(http.MethodPost, f.api+"/members", map[string]any{"email": user.Email, "role_id": role.ID}, f.token), http.StatusCreated)
	return f.GetToken(user)
}

// Someone who may not look around the project gets one answer for every path.
func TestPathsAreHiddenFromMembersWhoCannotRead(t *testing.T) {
	f := newPathFixture(t)
	file := f.put(t, "Secret", "x")
	renamer := f.member(t, "blind_renamer", "file.rename", "folder.rename", "file.move", "folder.move")
	downloader := f.member(t, "blind_downloader", "file.download")
	sharer := f.member(t, "blind_sharer", "share.manage")

	for _, path := range []string{"Secret", "Secret/report.txt", "Secret/none.txt", "Secret/report.txt/"} {
		for name, res := range map[string]*httptest.ResponseRecorder{
			"change a file":   f.Request(http.MethodPatch, f.api+"/files"+at(path), map[string]any{}, renamer),
			"change a folder": f.Request(http.MethodPatch, f.api+"/folders"+at(path), map[string]any{}, renamer),
			"move into it":    f.Request(http.MethodPatch, f.api+"/files/"+file.ID.String(), map[string]any{"folder_path": path}, renamer),
			"ZIP":             f.Request(http.MethodGet, f.api+"/download-zip"+at(path), nil, downloader),
			"list shares":     f.Request(http.MethodGet, f.api+"/shares?resource_path="+url.QueryEscape(path), nil, sharer),
			"share":           f.Request(http.MethodPost, f.api+"/share-links", map[string]any{"resource_path": path}, sharer),
		} {
			if res.Code != http.StatusForbidden {
				t.Errorf("%s at %q = %d, want 403: %s", name, path, res.Code, res.Body)
			}
		}
	}
}

func TestLinkCannotGiveMoreAccessThanItsCreatorHas(t *testing.T) {
	f := newPathFixture(t)
	f.AssertStatus(f.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{"share_allow_upload_links": true}, f.token), http.StatusOK)
	file := f.put(t, "Secret", "x")
	sharer := f.member(t, "only_shares", "share.manage")
	dropper := f.member(t, "shares_and_uploads", "share.manage", "file.upload")
	reader := f.member(t, "shares_and_reads", "share.manage", "folder.read", "file.read", "file.download")
	folder := map[string]any{"resource_type": "folder", "resource_id": file.FolderID}
	drop := map[string]any{"resource_type": "folder", "resource_id": file.FolderID, "allow_upload": true}
	single := map[string]any{"resource_type": "file", "resource_id": file.ID}
	for _, tc := range []struct {
		name, token string
		body        map[string]any
		want        int
	}{
		{"folder without read", sharer, folder, http.StatusForbidden},
		{"file without read", sharer, single, http.StatusForbidden},
		{"drop without upload", sharer, drop, http.StatusForbidden},
		{"drop without read", dropper, drop, http.StatusCreated},
		{"folder with upload only", dropper, folder, http.StatusForbidden},
		{"drop with read only", reader, drop, http.StatusForbidden},
		{"folder with read", reader, folder, http.StatusCreated},
		{"file with read", reader, single, http.StatusCreated},
	} {
		res := f.Request(http.MethodPost, f.api+"/share-links", tc.body, tc.token)
		if res.Code != tc.want || (tc.want == http.StatusForbidden && !strings.Contains(res.Body.String(), "more access than you have")) {
			t.Errorf("%s = %d, want %d: %s", tc.name, res.Code, tc.want, res.Body)
		}
	}
}

func TestPatchNeedsOnlyThePermissionsForItsFields(t *testing.T) {
	f := newPathFixture(t)
	file := f.put(t, "Reports", "x")
	token := f.member(t, "renamer", "folder.read", "file.read", "file.rename", "folder.rename")

	for _, tc := range []struct {
		path string
		body map[string]any
		want int
	}{
		{"/files/" + file.ID.String(), map[string]any{"folder_path": "/"}, http.StatusForbidden},
		{"/files/" + file.ID.String(), map[string]any{"name": "refused.txt", "ttl_days": 3}, http.StatusForbidden},
		{"/files" + at("Reports/report.txt"), map[string]any{"name": "b.txt"}, http.StatusOK},
		{"/folders" + at("Reports"), map[string]any{"default_ttl_days": 3}, http.StatusForbidden},
		{"/folders" + at("Reports"), map[string]any{"name": "Renamed"}, http.StatusOK},
	} {
		if res := f.Request(http.MethodPatch, f.api+tc.path, tc.body, token); res.Code != tc.want {
			t.Errorf("PATCH %s %v = %d, want %d: %s", tc.path, tc.body, res.Code, tc.want, res.Body)
		}
	}
	got := decodeData[fileWithPath](t, f.Request(http.MethodGet, f.api+"/files/"+file.ID.String(), nil, f.token), http.StatusOK)
	if got.Path != "/Renamed/b.txt" || got.ExpiresAt != nil {
		t.Errorf("file = %+v", got)
	}
}

func TestSearchAndZIPByPath(t *testing.T) {
	f := newPathFixture(t)
	inside := f.put(t, "Reports/2026", "inside")
	f.put(t, "Other", "outside")

	found := decodeData[struct{ Files []fileWithPath }](t, f.Request(http.MethodGet, f.api+"/search?q=report&folder_path=Reports", nil, f.token), http.StatusOK)
	if len(found.Files) != 1 || found.Files[0].ID != inside.ID {
		t.Errorf("search found %+v", found.Files)
	}
	assertFailure(t, f.Request(http.MethodGet, f.api+"/search?q=report&folder_path=None", nil, f.token), http.StatusNotFound, "folder_not_found", "/None")

	res := f.Request(http.MethodGet, f.api+"/download-zip"+at("Reports")+"&path=Other/report.txt&item=folder:"+inside.FolderID.String(), nil, f.token)
	f.AssertStatus(res, http.StatusOK)
	archive, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range archive.File {
		names = append(names, entry.Name)
	}
	if !slices.Contains(names, "Reports/2026/report.txt") || !slices.Contains(names, "report.txt") {
		t.Errorf("ZIP holds %q", names)
	}
	assertFailure(t, f.Request(http.MethodGet, f.api+"/download-zip"+at("None"), nil, f.token), http.StatusNotFound, "entry_not_found", "/None")
}

func TestShareByPathEmailAndTeamName(t *testing.T) {
	f := newPathFixture(t)
	file := f.put(t, "Clients/Acme", "x")
	guest := f.CreateUser("guest@test.com", "Guest", false)
	f.CreateGroup(f.owner, "Design")
	shares, links := f.api+"/shares", f.api+"/share-links"

	f.AssertStatus(f.Request(http.MethodPost, shares, map[string]any{
		"resource_path": "Clients/Acme", "role": "viewer", "subjects": []map[string]any{
			{"type": "user", "email": "Guest@Test.com"}, {"type": "group", "name": "Design"}, {"type": "user", "id": guest.ID},
		},
	}, f.token), http.StatusCreated)
	granted := decodeData[[]handler.ShareGrantResponse](t, f.Request(http.MethodGet, shares+"?resource_path=Clients/Acme", nil, f.token), http.StatusOK)
	var subjects []string
	for _, grant := range granted {
		if grant.Subject.User != nil {
			subjects = append(subjects, grant.Subject.User.Email)
		} else {
			subjects = append(subjects, grant.Subject.Group.Name)
		}
	}
	slices.Sort(subjects)
	if !slices.Equal(subjects, []string{"Design", "guest@test.com"}) {
		t.Errorf("grants = %+v", granted)
	}

	share := func(change map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{"resource_path": "Clients/Acme", "role": "viewer", "subjects": []map[string]any{{"type": "user", "email": guest.Email}}}
		for key, value := range change {
			body[key] = value
		}
		return f.Request(http.MethodPost, shares, body, f.token)
	}
	assertFailure(t, share(map[string]any{"resource_path": "None"}), http.StatusNotFound, "entry_not_found", "/None")
	assertFailure(t, share(map[string]any{"resource_id": file.ID}), http.StatusBadRequest, "conflicting_parameters", "resource_path")
	assertFailure(t, share(map[string]any{"subjects": []map[string]any{{"type": "user", "email": "nobody@test.com"}}}), http.StatusNotFound, "user_not_found", "nobody@test.com")
	assertFailure(t, share(map[string]any{"subjects": []map[string]any{{"type": "group", "name": "Nobody"}}}), http.StatusNotFound, "group_not_found", "Nobody")
	assertFailure(t, share(map[string]any{"subjects": []map[string]any{{"type": "group", "email": guest.Email}}}), http.StatusBadRequest, "invalid_request", "email for a user")

	link := decodeData[model.ShareLink](t, f.Request(http.MethodPost, links, map[string]any{"resource_path": "Clients/Acme/report.txt"}, f.token), http.StatusCreated)
	if link.ResourceType != model.ResourceTypeFile || link.ResourceID != file.ID || !strings.HasSuffix(link.URL, "/s/"+link.Token) || !strings.HasPrefix(link.URL, "http") {
		t.Errorf("link = %+v", link)
	}
	listed := decodeData[[]model.ShareLink](t, f.Request(http.MethodGet, links+"?resource_path=Clients/Acme/report.txt", nil, f.token), http.StatusOK)
	if len(listed) != 1 || listed[0].ID != link.ID {
		t.Errorf("links = %+v", listed)
	}
}

func TestPublicLinkHidesTheFoldersAboveIt(t *testing.T) {
	f := newPathFixture(t)
	f.put(t, "Clients/Acme/Drafts/Old", "x")
	link := decodeData[model.ShareLink](t, f.Request(http.MethodPost, f.api+"/share-links", map[string]any{"resource_path": "Clients/Acme"}, f.token), http.StatusCreated)
	type contents struct {
		model.Folder
		Folders []model.Folder
	}
	url := "/api/v1/s/" + link.Token + "/contents"
	top := decodeData[contents](t, f.Request(http.MethodGet, url, nil, ""), http.StatusOK)
	if top.Path != "/" || len(top.Folders) != 1 || top.Folders[0].Path != "/Drafts" {
		t.Fatalf("top of the link = %+v", top)
	}
	res := f.Request(http.MethodGet, url+"?folder_id="+top.Folders[0].ID.String(), nil, "")
	drafts := decodeData[contents](t, res, http.StatusOK)
	if drafts.Path != "/Drafts" || len(drafts.Folders) != 1 || drafts.Folders[0].Path != "/Drafts/Old" || bytes.Contains(res.Body.Bytes(), []byte("Clients")) {
		t.Errorf("folder in the link = %s", res.Body)
	}
}

func (f *pathFixture) startUpload(metadata map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, f.api+"/upload/", nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", "3")
	req.Header.Set("Upload-Metadata", tusMetadata(metadata))
	return f.do(req)
}

func (f *pathFixture) finishUpload(t *testing.T, started *httptest.ResponseRecorder) {
	t.Helper()
	f.AssertStatus(started, http.StatusCreated)
	req := httptest.NewRequest(http.MethodPatch, started.Header().Get("Location"), bytes.NewReader([]byte("new")))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	f.AssertStatus(f.do(req), http.StatusNoContent)
}

func TestResumableUploadByPath(t *testing.T) {
	f := newPathFixture(t)
	fileAt := func(path string) fileWithPath {
		t.Helper()
		return decodeData[fileWithPath](t, f.Request(http.MethodGet, f.api+"/files"+at(path), nil, f.token), http.StatusOK)
	}

	assertUploadRefused := func(metadata map[string]string, status int, mentions string) {
		t.Helper()
		res := f.startUpload(metadata)
		if res.Code != status || !bytes.Contains(res.Body.Bytes(), []byte(mentions)) {
			t.Errorf("upload %v = %d %s, want %d that mentions %q", metadata, res.Code, res.Body, status, mentions)
		}
	}
	assertUploadRefused(map[string]string{"filename": "a.txt", "folder_path": "Big/2026"}, http.StatusNotFound, "create_parents=true")
	assertUploadRefused(map[string]string{"filename": "a.txt", "create_parents": "true"}, http.StatusBadRequest, "needs folder_path")
	assertUploadRefused(map[string]string{"filename": "a.txt", "folder_path": "Big", "create_parents": "yes"}, http.StatusBadRequest, "create_parents")
	assertUploadRefused(map[string]string{"filename": "a.txt", "folder_path": "/", "folder_id": f.GetRootFolder(f.project).ID.String()}, http.StatusBadRequest, "not both")

	f.finishUpload(t, f.startUpload(map[string]string{"filename": "a.txt", "folder_path": "Big/2026", "create_parents": "true"}))
	first := fileAt("Big/2026/a.txt")

	if _, err := f.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes = 4 WHERE id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}
	late := map[string]string{"filename": "a.txt", "folder_path": "Late/2026", "create_parents": "true"}
	if res := f.startUpload(late); res.Code != http.StatusInsufficientStorage {
		t.Errorf("upload over the quota = %d", res.Code)
	}
	uploader := *f
	uploader.token = f.member(t, "only_uploads", "file.upload")
	if res := uploader.startUpload(late); res.Code != http.StatusForbidden {
		t.Errorf("new folders without folder.create = %d, want 403", res.Code)
	}
	if got := f.folderPaths(t); !slices.Equal(got, []string{"/", "/Big", "/Big/2026"}) {
		t.Errorf("folders = %q", got)
	}
	if _, err := f.DB.Pool.Exec(t.Context(), `UPDATE projects SET storage_quota_bytes = NULL WHERE id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}

	// replace needs no IDs, and makes a new file when there is nothing to replace.
	replace := map[string]string{"filename": "a.txt", "folder_path": "Big/2026", "conflict_policy": "replace"}
	f.finishUpload(t, f.startUpload(replace))
	if got := fileAt("Big/2026/a.txt"); got.ID != first.ID || got.RevisionID == first.RevisionID {
		t.Errorf("replaced file = %+v, want a new version of %s", got, first.ID)
	}
	replace["filename"] = "b.txt"
	f.finishUpload(t, f.startUpload(replace))
	if got := fileAt("Big/2026/b.txt"); got.ID == first.ID {
		t.Error("a new name replaced another file")
	}
	guess := map[string]string{"filename": "a.txt", "folder_path": "Big/2026", "conflict_policy": "replace", "expected_revision_id": first.RevisionID.String()}
	if res := uploader.startUpload(guess); res.Code != http.StatusForbidden {
		t.Errorf("replacing without file.delete = %d, want 403", res.Code)
	}
	replace["expected_revision_id"] = first.RevisionID.String()
	if res := f.startUpload(replace); res.Code != http.StatusConflict {
		t.Errorf("replacing an old version = %d, want 409", res.Code)
	}
}

func TestMembersAndTeamsByName(t *testing.T) {
	f := newPathFixture(t)
	person := f.CreateUser("person@test.com", "Person", false)
	member := f.api + "/members/" + url.PathEscape("Person@test.com")
	f.AssertStatus(f.Request(http.MethodPost, f.api+"/members", map[string]any{"email": person.Email, "role": "viewer"}, f.token), http.StatusCreated)
	f.AssertStatus(f.Request(http.MethodPatch, member, map[string]any{"role": "editor"}, f.token), http.StatusOK)
	members := decodeData[[]model.ProjectMemberWithUser](t, f.Request(http.MethodGet, f.api+"/members", nil, f.token), http.StatusOK)
	if !slices.ContainsFunc(members, func(m model.ProjectMemberWithUser) bool { return m.UserID == person.ID && m.Role == model.RoleEditor }) {
		t.Errorf("members = %+v", members)
	}
	f.AssertStatus(f.Request(http.MethodDelete, member, nil, f.token), http.StatusNoContent)
	assertFailure(t, f.Request(http.MethodDelete, member, nil, f.token), http.StatusNotFound, "member_not_found", "member")
	assertFailure(t, f.Request(http.MethodDelete, f.api+"/members/person", nil, f.token), http.StatusBadRequest, "invalid_request", "email or user ID")

	team := "/api/v1/groups/" + f.CreateGroup(f.owner, "Design").ID.String()
	for _, tc := range []struct {
		path string
		body map[string]any
		want int
	}{
		{"/members", map[string]any{"email": person.Email}, http.StatusNoContent},
		{"/members", map[string]any{"email": person.Email, "user_id": person.ID}, http.StatusBadRequest},
		{"/members", map[string]any{"email": "nobody@test.com"}, http.StatusNotFound},
		{"/projects", map[string]any{"project_slug": "paths", "role": "viewer"}, http.StatusNoContent},
		{"/projects", map[string]any{"project_slug": "none", "role": "viewer"}, http.StatusNotFound},
		{"/projects", map[string]any{"role": "viewer"}, http.StatusBadRequest},
	} {
		if res := f.Request(http.MethodPost, team+tc.path, tc.body, f.token); res.Code != tc.want {
			t.Errorf("POST %s %v = %d, want %d: %s", tc.path, tc.body, res.Code, tc.want, res.Body)
		}
	}
	// Person is no longer a member, so only the team can give access.
	f.AssertStatus(f.Request(http.MethodGet, f.api, nil, f.GetToken(person)), http.StatusOK)
}

func TestPatchKeepsWhatItOmitsAndClearsNull(t *testing.T) {
	f := newPathFixture(t)
	team := f.CreateGroup(f.owner, "Design")
	patch := func(body string) model.Project {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, f.api, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer "+f.token)
		return decodeData[model.Project](t, f.do(req), http.StatusOK)
	}
	patch(`{"storage_quota_bytes": 1000, "owner_group_id": "` + team.ID.String() + `"}`)
	if got := patch(`{"description": "New"}`); got.StorageQuotaBytes == nil || got.OwnerGroupID == nil {
		t.Errorf("project after another change = %+v", got)
	}
	if got := patch(`{"storage_quota_bytes": null, "owner_group_id": null}`); got.StorageQuotaBytes != nil || got.OwnerGroupID != nil {
		t.Errorf("project after clearing = %+v", got)
	}

	role := createRole(t, f.TestEnv, f.token, map[string]any{
		"slug": "reader", "scope": "project", "display_name": "Reader", "permissions": []string{"project.read", "file.read"},
	})
	path := "/api/v1/admin/roles/" + role.ID.String()
	got := decodeData[repository.RoleDefinition](t, f.Request(http.MethodPatch, path, map[string]any{"display_name": "Renamed"}, f.token), http.StatusOK)
	if got.DisplayName != "Renamed" || len(got.Permissions) != 2 {
		t.Errorf("renamed role = %+v", got)
	}
	assertFailure(t, f.Request(http.MethodPatch, path, map[string]any{"slug": "other"}, f.token), http.StatusBadRequest, "invalid_request", "slug and scope")
}
