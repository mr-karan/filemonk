package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const fileTTLCap = 10
const fileTTLSettings = "/api/v1/admin/settings"
const fileTTLBackfill = fileTTLSettings + "/file-ttl-backfill"

func TestStoredPersonalDefaultLifetimeClamp(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	token := env.GetToken(admin)
	saveWorkspaceSettings(t, env, token, map[string]any{"personal_workspaces_enabled": true})
	project := openWorkspace(t, env, token)
	root := env.GetRootFolder(&project)

	fields := map[string]json.RawMessage{
		"personal_workspaces_enabled": json.RawMessage("false"),
		"max_ttl_days":                json.RawMessage("30"),
		"personal_default_ttl_days":   json.RawMessage("90"),
	}
	assertStorageLimitError(t, env.Request(http.MethodPut, fileTTLSettings, fields, token),
		http.StatusBadRequest, "default personal file lifetime cannot exceed the effective maximum of 30 days")
	repo := repository.NewSettingsRepository(env.DB)
	if err := repo.SetMany(t.Context(), func(map[string]json.RawMessage) (map[string]json.RawMessage, error) { return fields, nil }, admin.ID, nil); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	settings, err := service.NewSettingsService(t.Context(), repo, logger)
	if err != nil {
		t.Fatalf("load stored settings: %v", err)
	}
	if got := settings.Get().PersonalDefaultTTLDays; got != 30 {
		t.Fatalf("effective personal default = %d days, want 30", got)
	}
	if err := settings.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Count(got, "level=WARN") != 1 ||
		!strings.Contains(got, "stored_days=90 effective_days=30") {
		t.Fatalf("wanted one warning with the stored and effective lifetimes, got %q", got)
	}
	stored, err := repo.All(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(stored["personal_default_ttl_days"]); got != "90" {
		t.Fatalf("stored personal default = %s days, want 90", got)
	}
	if err := env.Settings.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}

	const name = "inherited.txt"
	started := time.Now().UTC()
	req := fileTTLMultipart(t, "/api/v1/projects/"+project.Slug+"/files", token, name, "",
		map[string]string{"folder_id": root.ID.String()})
	env.AssertStatus(sendStorageRequest(env, req), http.StatusCreated)
	assertFileTTL(t, storageTestFile(t, env, root.ID, name).ExpiresAt, started, 30)
}

func TestFileTTLCapAcrossUploadSurfaces(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.RateLimit.AnonymousUploads = 100 })
	admin := env.CreateUser("admin@example.com", "Admin", true)
	guest := env.CreateUser("guest@example.com", "Guest", false)
	project := env.CreateProject(admin, "Lifetimes", "lifetimes")
	team := env.CreateGroup(admin, "Lifetime defaults")
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE projects SET owner_group_id = $2 WHERE id = $1", project.ID, team.ID); err != nil {
		t.Fatal(err)
	}
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, admin, "parent", &root.ID)
	folder := env.CreateFolder(project, admin, "files", &parent.ID)
	adminToken, guestToken := env.GetToken(admin), env.GetToken(guest)
	base := "/api/v1/projects/" + project.Slug
	davBase := "/dav/" + project.Slug
	env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings,
		map[string]any{"max_ttl_days": fileTTLCap, "share_allow_upload_links": true}, adminToken), http.StatusOK)
	_, pat, err := env.PATRepo.Create(t.Context(), admin.ID, "dav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceID: folder.ID, ResourceType: model.ResourceTypeFolder,
		SubjectType: model.ShareSubjectUser, SubjectID: guest.ID, Role: model.RoleUploader, CreatedBy: admin.ID,
	}); err != nil {
		t.Fatal(err)
	}
	var link struct{ Data model.ShareLink }
	drop := env.Request(http.MethodPost, base+"/share-links", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID, "allow_upload": true,
	}, adminToken)
	env.AssertStatus(drop, http.StatusCreated)
	if err := json.Unmarshal(drop.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}
	source := env.CreateFile(root, admin, "copy-source.txt", []byte("source"))

	tus := func(t *testing.T, name, rawTTL string, replaced *model.File) *http.Request {
		t.Helper()
		metadata := map[string]string{"filename": name, "folder_id": folder.ID.String(), "ttl_days": rawTTL}
		if rawTTL == "clear" {
			delete(metadata, "ttl_days")
			metadata["clear_ttl"] = "true"
		}
		if replaced != nil {
			metadata["conflict_policy"] = "replace"
			metadata["replace_file_id"] = replaced.ID.String()
			metadata["expected_revision_id"] = replaced.RevisionID.String()
		}
		var pairs []string
		for key, value := range metadata {
			if value != "" {
				pairs = append(pairs, key+" "+base64.StdEncoding.EncodeToString([]byte(value)))
			}
		}
		req := httptest.NewRequest(http.MethodPost, base+"/upload/", nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Length", "0")
		req.Header.Set("Upload-Metadata", strings.Join(pairs, ","))
		return req
	}
	multipartProject := func(t *testing.T, name, rawTTL string, replaced *model.File) *http.Request {
		t.Helper()
		fields := map[string]string{"folder_id": folder.ID.String()}
		if replaced != nil {
			fields["conflict_policy"] = "replace"
		}
		return fileTTLMultipart(t, base+"/files", adminToken, name, rawTTL, fields)
	}
	dav := func(method, name, rawTTL string) *http.Request {
		target := davBase + folder.Path + "/" + name
		req := httptest.NewRequest(http.MethodPut, target, strings.NewReader("upload"))
		if method == "COPY" {
			req = httptest.NewRequest(method, davBase+"/"+source.Name, nil)
			req.Header.Set("Destination", target)
		}
		req.SetBasicAuth(admin.Email, pat)
		if rawTTL == "clear" {
			req.Header.Set("X-File-Clear-TTL", "true")
		} else if rawTTL != "" {
			req.Header.Set("X-File-TTL-Days", rawTTL)
		}
		return req
	}

	type uploadRequest func(*testing.T, string, string, *model.File) *http.Request
	davRequest := func(method string) uploadRequest {
		return func(_ *testing.T, name, rawTTL string, _ *model.File) *http.Request {
			return dav(method, name, rawTTL)
		}
	}
	dropRequest := func(token string) uploadRequest {
		return func(t *testing.T, name, rawTTL string, _ *model.File) *http.Request {
			return fileTTLMultipart(t, "/api/v1/s/"+link.Data.Token+"/upload", token, name, rawTTL, nil)
		}
	}
	for _, surface := range []struct {
		name       string
		request    uploadRequest
		replace    bool
		acceptsTTL bool
		success    int
	}{
		{"tus", tus, false, true, http.StatusCreated},
		{"multipart", multipartProject, false, true, http.StatusCreated},
		{"folder-grant", func(t *testing.T, name, rawTTL string, _ *model.File) *http.Request {
			return fileTTLMultipart(t, "/api/v1/shared/folders/"+folder.ID.String()+"/files", guestToken, name, rawTTL, nil)
		}, false, false, http.StatusCreated},
		{"share-link", dropRequest(guestToken), false, false, http.StatusCreated},
		{"public-drop", dropRequest(""), false, false, http.StatusCreated},
		{"dav-put", davRequest(http.MethodPut), false, true, http.StatusCreated},
		{"dav-copy", davRequest("COPY"), false, true, http.StatusCreated},
		{"tus-version", tus, true, true, http.StatusCreated},
		{"multipart-version", multipartProject, true, true, http.StatusCreated},
		{"dav-put-version", davRequest(http.MethodPut), true, true, http.StatusNoContent},
		{"dav-copy-version", davRequest("COPY"), true, true, http.StatusNoContent},
	} {
		t.Run(surface.name, func(t *testing.T) {
			below, above, zero := 3, 20, 0
			type uploadCase struct {
				name     string
				folder   *int
				team     *int
				instance int
				cap      int
				explicit string
				wantDays int
				bad      bool
				keep     bool
			}
			cases := []uploadCase{
				{name: "inherited-missing", cap: fileTTLCap, wantDays: fileTTLCap},
				{name: "inherited-zero", cap: fileTTLCap, folder: &zero, wantDays: fileTTLCap},
				{name: "inherited-folder-below", cap: fileTTLCap, folder: &below, wantDays: below},
				{name: "inherited-folder-above", cap: fileTTLCap, folder: &above, wantDays: fileTTLCap},
				{name: "inherited-instance", cap: fileTTLCap, instance: 6, wantDays: 6},
				{name: "inherited-team-below", cap: fileTTLCap, team: &below, instance: 6, wantDays: below},
				{name: "inherited-team-above", cap: fileTTLCap, team: &above, instance: 6, wantDays: fileTTLCap},
			}
			if surface.acceptsTTL {
				cases = append(cases,
					uploadCase{name: "explicit-zero", cap: fileTTLCap, explicit: "0", bad: true},
					uploadCase{name: "explicit-clear", cap: fileTTLCap, explicit: "clear", bad: true},
					uploadCase{name: "explicit-below", cap: fileTTLCap, folder: &above, explicit: "3", wantDays: below},
					uploadCase{name: "explicit-above", cap: fileTTLCap, explicit: "20", bad: true},
					uploadCase{name: "uncapped-huge", explicit: "1000000000", bad: true},
				)
			} else {
				cases = append(cases,
					uploadCase{name: "uncapped-clear", folder: &below, explicit: "clear", bad: true},
					uploadCase{name: "uncapped-ttl", folder: &below, explicit: "3", bad: true},
					uploadCase{name: "capped-clear", cap: fileTTLCap, folder: &below, explicit: "clear", bad: true},
					uploadCase{name: "capped-ttl", cap: fileTTLCap, folder: &below, explicit: "3", bad: true},
				)
			}
			if surface.replace {
				cases = append(cases, uploadCase{name: "keep-in-cap-expiry", cap: fileTTLCap, folder: &below, keep: true})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings,
						map[string]int{"max_ttl_days": tc.cap, "default_ttl_days": tc.instance}, adminToken), http.StatusOK)
					// Seed existing inherited policy values, including values above the cap.
					if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE folders SET default_ttl_days = $2 WHERE id = $1", parent.ID, tc.folder); err != nil {
						t.Fatal(err)
					}
					if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE groups SET default_ttl_days = $2 WHERE id = $1", team.ID, tc.team); err != nil {
						t.Fatal(err)
					}
					name := surface.name + "-" + tc.name + ".txt"
					var existing *model.File
					var currentExpiry time.Time
					if surface.replace {
						existing = env.CreateFile(folder, admin, name, []byte("old"))
						if tc.keep {
							currentExpiry = time.Now().UTC().AddDate(0, 0, 8).Truncate(time.Second)
							endpoint := base + "/files/" + existing.ID.String() + "/metadata"
							env.AssertStatus(env.Request(http.MethodPatch, endpoint,
								map[string]time.Time{"expires_at": currentExpiry}, adminToken), http.StatusOK)
						}
					}
					started := time.Now().UTC()
					resp := httptest.NewRecorder()
					env.Router.ServeHTTP(resp, surface.request(t, name, tc.explicit, existing))
					switch {
					case tc.bad && !surface.acceptsTTL:
						assertFailure(t, resp, http.StatusBadRequest, "unknown_field", "")
					case tc.bad && tc.cap > 0:
						assertTTLCapRejection(t, resp)
					case tc.bad:
						if resp.Code != http.StatusBadRequest {
							t.Fatalf("wanted a 400 for an unrepresentable expiry, got %d %s", resp.Code, resp.Body.String())
						}
					default:
						if resp.Code != surface.success {
							t.Fatalf("wanted %d, got %d %s", surface.success, resp.Code, resp.Body.String())
						}
					}
					file, err := env.Tree.GetByNameInFolder(t.Context(), folder.ID, name)
					if err != nil {
						t.Fatal(err)
					}
					if tc.bad {
						if existing == nil && file != nil ||
							existing != nil && (file == nil || file.RevisionID != existing.RevisionID || file.ExpiresAt != nil) {
							t.Fatalf("refused upload changed the file: %+v", file)
						}
						return
					}
					if file == nil || (existing != nil && file.RevisionID == existing.RevisionID) {
						t.Fatalf("upload did not publish its content: %+v", file)
					}
					if tc.keep {
						if file.ExpiresAt == nil || !file.ExpiresAt.Equal(currentExpiry) {
							t.Fatalf("expiry = %v, want existing expiry %s", file.ExpiresAt, currentExpiry)
						}
						return
					}
					wantDays := tc.wantDays
					if surface.replace && tc.explicit == "" {
						wantDays = tc.cap
					}
					assertFileTTL(t, file.ExpiresAt, started, wantDays)
				})
			}
		})
	}
}

func fileTTLMultipart(t *testing.T, endpoint, token, name, ttl string, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	switch ttl {
	case "":
	case "clear":
		if err := form.WriteField("clear_ttl", "true"); err != nil {
			t.Fatal(err)
		}
	default:
		if err := form.WriteField("ttl_days", ttl); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range fields {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "content"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, endpoint, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func assertTTLCapRejection(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), strconv.Itoa(fileTTLCap)+" days") {
		t.Fatalf("wanted a 400 naming the cap, got %d %s", resp.Code, resp.Body.String())
	}
}

func assertFileTTL(t *testing.T, expiry *time.Time, started time.Time, days int) {
	t.Helper()
	lower := started.AddDate(0, 0, days).Add(-time.Microsecond)
	upper := time.Now().UTC().AddDate(0, 0, days)
	if expiry == nil || expiry.Before(lower) || expiry.After(upper) {
		t.Fatalf("expiry = %v, want between %s and %s", expiry, lower, upper)
	}
}

func TestFileTTLCapValidatesEditsAndInheritedTeamDefaults(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	project := env.CreateProject(admin, "Expiry edits", "expiry-edits")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, admin, "files", &root.ID)
	file := env.CreateFile(folder, admin, "report.txt", []byte("data"))
	team := env.CreateGroup(admin, "Reports")
	token := env.GetToken(admin)
	base := "/api/v1/projects/" + project.Slug
	folderEndpoint := base + "/folders/" + folder.ID.String() + "/retention"
	fileEndpoint := base + "/files/" + file.ID.String() + "/metadata"
	teamEndpoint := "/api/v1/groups/" + team.ID.String() + "/limits"

	request := func(method, path string, body map[string]any) *httptest.ResponseRecorder {
		return env.Request(method, path, body, token)
	}
	env.AssertStatus(request(http.MethodPut, teamEndpoint, map[string]any{"default_ttl_days": 20}), http.StatusOK)
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE projects SET owner_group_id = $2 WHERE id = $1", project.ID, team.ID); err != nil {
		t.Fatal(err)
	}
	assertTTLCapRejection(t, request(http.MethodPut, fileTTLSettings,
		map[string]any{"default_ttl_days": 11, "max_ttl_days": fileTTLCap}))
	env.AssertStatus(request(http.MethodPut, fileTTLSettings, map[string]any{"max_ttl_days": fileTTLCap}), http.StatusOK)

	savedTeam, err := env.GroupRepo.GetByID(t.Context(), team.ID)
	if err != nil || savedTeam == nil {
		t.Fatalf("loading team limits: %v", err)
	}
	limits := service.NewLimitsService(env.ProjectRepo, env.Tree, env.Settings, slog.New(slog.DiscardHandler))
	if groupTTL, projectTTL := limits.ForGroup(savedTeam).DefaultTTLDays, limits.ForProject(t.Context(), project.ID).DefaultTTLDays; groupTTL != fileTTLCap || projectTTL != fileTTLCap {
		t.Fatalf("effective lifetimes: team %d, project %d, want %d for both", groupTTL, projectTTL, fileTTLCap)
	}

	now := time.Now().UTC()
	for _, tc := range []struct {
		name, method, path string
		body               map[string]any
	}{
		{"file too late", http.MethodPatch, fileEndpoint, map[string]any{"expires_at": now.AddDate(0, 0, 11)}},
		{"clear file", http.MethodPatch, fileEndpoint, map[string]any{"clear_ttl": true}},
		{"file day count above cap", http.MethodPatch, fileEndpoint, map[string]any{"ttl_days": fileTTLCap + 1}},
		{"file day count zero", http.MethodPatch, fileEndpoint, map[string]any{"ttl_days": 0}},
		{"create folder with zero", http.MethodPost, base + "/folders", map[string]any{"name": "new-folder", "default_ttl_days": 0}},
		{"create folder above cap", http.MethodPost, base + "/folders", map[string]any{"name": "new-folder", "default_ttl_days": 11}},
		{"edit folder with zero", http.MethodPatch, folderEndpoint, map[string]any{"default_ttl_days": 0}},
		{"edit folder above cap", http.MethodPatch, folderEndpoint, map[string]any{"default_ttl_days": 11}},
		{"edit team with zero", http.MethodPut, teamEndpoint, map[string]any{"default_ttl_days": 0}},
		{"edit team above cap", http.MethodPut, teamEndpoint, map[string]any{"default_ttl_days": 11}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTTLCapRejection(t, request(tc.method, tc.path, tc.body))
		})
	}

	started := time.Now().UTC()
	resp := request(http.MethodPatch, fileEndpoint, map[string]any{"ttl_days": fileTTLCap})
	env.AssertStatus(resp, http.StatusOK)
	var updated struct{ Data model.File }
	if err := json.Unmarshal(resp.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	assertFileTTL(t, updated.Data.ExpiresAt, started, fileTTLCap)

	env.AssertStatus(request(http.MethodPatch, fileEndpoint, map[string]any{
		"ttl_days": 1, "expires_at": now.AddDate(0, 0, 2),
	}), http.StatusBadRequest)

	allowed := now.AddDate(0, 0, 2).Truncate(time.Second)
	env.AssertStatus(request(http.MethodPatch, fileEndpoint, map[string]any{"expires_at": allowed}), http.StatusOK)
	env.AssertStatus(request(http.MethodPatch, folderEndpoint, map[string]any{"default_ttl_days": 1}), http.StatusOK)
	env.AssertStatus(request(http.MethodPatch, folderEndpoint, map[string]any{"clear_ttl": true}), http.StatusOK)

	upload := func(name string, wantDays int, replace bool) {
		t.Helper()
		fields := map[string]string{"folder_id": folder.ID.String()}
		if replace {
			fields["conflict_policy"] = "replace"
		}
		started := time.Now().UTC()
		resp := httptest.NewRecorder()
		env.Router.ServeHTTP(resp, fileTTLMultipart(t, base+"/files", token, name, "", fields))
		env.AssertStatus(resp, http.StatusCreated)
		got, err := env.Tree.GetByNameInFolder(t.Context(), folder.ID, name)
		if err != nil || got == nil {
			t.Fatalf("upload result: %v", err)
		}
		if replace {
			if got.ExpiresAt == nil || !got.ExpiresAt.Equal(allowed) {
				t.Fatalf("replacement extended an existing expiry: %v", got.ExpiresAt)
			}
			return
		}
		assertFileTTL(t, got.ExpiresAt, started, wantDays)
	}
	upload("legacy-team-default.txt", fileTTLCap, false)
	env.AssertStatus(request(http.MethodPut, teamEndpoint, map[string]any{"default_ttl_days": 4}), http.StatusOK)
	upload("team-default.txt", 4, false)
	upload(file.Name, 2, true)
	env.AssertStatus(request(http.MethodPut, teamEndpoint, map[string]any{"default_ttl_days": nil}), http.StatusOK)
	env.AssertStatus(request(http.MethodPut, fileTTLSettings, map[string]any{"default_ttl_days": 6}), http.StatusOK)
	upload("instance-default.txt", 6, false)

	// Moving an expired file or subtree out of the trash supplies a fresh
	// capped expiry even when the original file was created without one.
	for _, item := range []struct {
		root *model.Folder
		file *model.File
		path string
		id   string
	}{
		{folder, file, "/files/", file.ID.String()},
		{folder, nil, "/folders/", folder.ID.String()},
	} {
		if item.file == nil {
			item.file = env.CreateFile(item.root, admin, "subtree.txt", []byte("data"))
		}
		env.AssertStatus(request(http.MethodDelete, base+item.path+item.id, nil), http.StatusNoContent)
		if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = NOW() - interval '1 hour' WHERE id = $1", item.file.ID); err != nil {
			t.Fatal(err)
		}
		start := time.Now().UTC()
		env.AssertStatus(request(http.MethodPost, base+"/trash/"+item.id+"/restore", nil), http.StatusOK)
		got, err := env.Tree.GetProjectFile(t.Context(), item.file.ID, project.ID)
		if err != nil || got == nil {
			t.Fatalf("restored file: %v", err)
		}
		assertFileTTL(t, got.ExpiresAt, start, fileTTLCap)
	}
}

func TestFileTTLBackfillPreviewApplyAndRerun(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	guest := env.CreateUser("guest@example.com", "Guest", false)
	token := env.GetToken(admin)
	project := env.CreateProject(admin, "First project", "first")
	other := env.CreateProject(admin, "Second project", "second")
	root := env.GetRootFolder(project)
	otherRoot := env.GetRootFolder(other)
	short := env.CreateFile(root, admin, "keep-early.txt", []byte("short"))
	far := env.CreateFile(otherRoot, admin, "over-cap.txt", []byte("far"))
	trashed := env.CreateFile(root, admin, "trashed.txt", []byte("trash"))
	trashedFolder := env.CreateFolder(project, admin, "deleted-folder", &root.ID)
	trashedChild := env.CreateFile(trashedFolder, admin, "deleted-child.txt", []byte("trash"))
	base := "/api/v1/projects/" + project.Slug
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+trashed.ID.String(), nil, token), http.StatusNoContent)
	env.AssertStatus(env.Request(http.MethodDelete, base+"/folders/"+trashedFolder.ID.String(), nil, token), http.StatusNoContent)

	early := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = $2 WHERE id = $1", short.ID, early); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = NOW() + interval '60 days' WHERE id = $1", far.ID); err != nil {
		t.Fatal(err)
	}
	// Model a database clock ahead of the application when these files were created.
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO files (folder_id, name, size_bytes, mime_type, storage_key, uploaded_by, created_at)
		SELECT $1, 'batch-' || n || '.txt', 2, 'text/plain', 'test/batch-' || n, $2, NOW() + interval '1 hour'
		FROM generate_series(1, 501) n`, root.ID, admin.ID); err != nil {
		t.Fatal(err)
	}

	env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, map[string]int{"max_ttl_days": fileTTLCap}, token), http.StatusBadRequest)
	env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings, map[string]int{"max_ttl_days": fileTTLCap}, token), http.StatusOK)
	guestToken := env.GetToken(guest)
	env.AssertStatus(env.Request(http.MethodGet, fileTTLBackfill, nil, guestToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, map[string]int{"max_ttl_days": fileTTLCap}, guestToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, map[string]int{"max_ttl_days": 20}, token), http.StatusConflict)

	preview := func() []repository.FileTTLImpact {
		t.Helper()
		resp := env.Request(http.MethodGet, fileTTLBackfill, nil, token)
		env.AssertStatus(resp, http.StatusOK)
		var data struct {
			Data struct {
				MaxTTLDays int                        `json:"max_ttl_days"`
				Projects   []repository.FileTTLImpact `json:"projects"`
			}
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &data); err != nil || data.Data.MaxTTLDays != fileTTLCap {
			t.Fatalf("invalid preview: %s (%v)", resp.Body.String(), err)
		}
		return data.Data.Projects
	}
	impact := preview()
	if len(impact) != 2 || impact[0].ProjectID != project.ID || impact[0].FileCount != 501 || impact[0].SizeBytes != 1002 ||
		impact[1].ProjectID != other.ID || impact[1].FileCount != 1 || impact[1].SizeBytes != 3 {
		t.Fatalf("wrong preview: %+v", impact)
	}

	page := httptest.NewRequest(http.MethodGet, "/admin/settings/files", nil)
	page.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
	rendered := httptest.NewRecorder()
	env.Router.ServeHTTP(rendered, page)
	env.AssertStatus(rendered, http.StatusOK)
	for _, want := range []string{`data-cy="max-ttl-days"`, `data-cy="apply-file-ttl"`,
		"the maximum counts from today", project.Name, other.Name} {
		if !strings.Contains(rendered.Body.String(), want) {
			t.Errorf("server-rendered preview is missing %q", want)
		}
	}

	jobsPage := httptest.NewRequest(http.MethodGet, "/admin/jobs", nil)
	jobsPage.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
	jobs := httptest.NewRecorder()
	env.Router.ServeHTTP(jobs, jobsPage)
	env.AssertStatus(jobs, http.StatusOK)
	_, backfillRow, ok := strings.Cut(jobs.Body.String(), `data-name="`+repository.FileTTLBackfillJobID+`"`)
	backfillRow, _, _ = strings.Cut(backfillRow, "</tr>")
	if !ok || !strings.Contains(backfillRow, `href="/admin/settings/files"`) || strings.Contains(backfillRow, "Run now") {
		t.Fatalf("unexpected job actions: %s", backfillRow)
	}

	apply := func(runs, wantAffected int) {
		t.Helper()
		env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, map[string]int{"max_ttl_days": fileTTLCap}, token), http.StatusAccepted)
		deadline := time.Now().Add(5 * time.Second)
		for {
			var completed int
			err := env.DB.Pool.QueryRow(t.Context(), `
				SELECT run_count FROM background_jobs
				WHERE id = $1 AND pending_payload IS NULL AND lease_owner IS NULL`, repository.FileTTLBackfillJobID).Scan(&completed)
			if err == nil && completed == runs {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("backfill run %d did not finish: %v", runs, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		logs, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditSettingsFileTTLApply)})
		if err != nil || len(logs) != runs {
			t.Fatalf("backfill audit records: %d, %v", len(logs), err)
		}
		last := logs[0]
		if got := model.AuditAction(last.Action).Label(); got != "Applied maximum file lifetime" {
			t.Errorf("audit label = %q", got)
		}
		if last.UserID == nil || *last.UserID != admin.ID || last.ActorLabel != admin.Email ||
			fmt.Sprint(last.Metadata["max_ttl_days"]) != strconv.Itoa(fileTTLCap) ||
			fmt.Sprint(last.Metadata["rows_affected"]) != strconv.Itoa(wantAffected) {
			t.Fatalf("wrong backfill audit: %+v", last)
		}
	}
	started := time.Now().UTC()
	apply(1, int(impact[0].FileCount+impact[1].FileCount))
	if after := preview(); len(after) != 0 {
		t.Fatalf("files still exceed the cap: %+v", after)
	}
	var distinctDeadlines, changed int
	if err := env.DB.Pool.QueryRow(t.Context(), `
		SELECT count(DISTINCT expires_at), count(expires_at) FROM files
		WHERE name LIKE 'batch-%' OR id = $1`, far.ID).Scan(&distinctDeadlines, &changed); err != nil {
		t.Fatal(err)
	}
	if distinctDeadlines != 1 || changed != 502 {
		t.Fatalf("changed %d files with %d distinct deadlines", changed, distinctDeadlines)
	}
	got, err := env.Tree.GetProjectFile(t.Context(), far.ID, other.ID)
	if err != nil || got == nil {
		t.Fatalf("backfilled file: %v", err)
	}
	assertFileTTL(t, got.ExpiresAt, started, fileTTLCap)
	apply(2, 0)
	for _, file := range []*model.File{short, trashed, trashedChild} {
		var expiry *time.Time
		if err := env.DB.Pool.QueryRow(t.Context(), "SELECT expires_at FROM files WHERE id = $1", file.ID).Scan(&expiry); err != nil {
			t.Fatal(err)
		}
		if file == short && (expiry == nil || !expiry.Equal(early)) || file != short && expiry != nil {
			t.Errorf("unexpected expiry for %s: %v", file.Name, expiry)
		}
	}
}

func TestFileTTLBackfillAppliesPersonalCap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		instance int
		personal int
	}{
		{"personal only", 0, 3},
		{"both caps", 8, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.NewTestEnv(t)
			admin := env.CreateUser("admin@example.test", "Admin", true)
			token := env.GetToken(admin)
			saveWorkspaceSettings(t, env, token, map[string]any{"personal_workspaces_enabled": true})
			personal := openWorkspace(t, env, token)
			project := env.CreateProject(admin, "Regular project", "regular")
			personalFile := env.CreateFile(env.GetRootFolder(&personal), admin, "personal.txt", []byte("personal"))
			regularFile := env.CreateFile(env.GetRootFolder(project), admin, "regular.txt", []byte("regular"))
			settings := map[string]int{"max_ttl_days": tc.instance, "personal_max_ttl_days": tc.personal}
			env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings, settings, token), http.StatusOK)
			env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, map[string]int{
				"max_ttl_days": tc.instance, "personal_max_ttl_days": tc.personal + 1,
			}, token), http.StatusConflict)

			res := env.Request(http.MethodGet, fileTTLBackfill, nil, token)
			env.AssertStatus(res, http.StatusOK)
			var preview struct {
				Data struct {
					Projects []repository.FileTTLImpact
				}
			}
			if err := json.Unmarshal(res.Body.Bytes(), &preview); err != nil {
				t.Fatal(err)
			}
			wantProjects := 1
			if tc.instance > 0 {
				wantProjects++
			}
			if len(preview.Data.Projects) != wantProjects || (wantProjects == 1 && preview.Data.Projects[0].ProjectID != personal.ID) {
				t.Fatalf("unexpected preview: %+v", preview.Data.Projects)
			}
			page := workspaceSession(env, "/admin/settings/files", token)
			env.AssertStatus(page, http.StatusOK)
			if !strings.Contains(page.Body.String(), `data-cy="apply-file-ttl"`) {
				t.Fatal("settings page does not offer to apply the personal cap")
			}

			started := time.Now().UTC()
			for _, affected := range []int{wantProjects, 0} {
				env.AssertStatus(env.Request(http.MethodPost, fileTTLBackfill, settings, token), http.StatusAccepted)
				// The endpoint starts the job asynchronously. Wait for its
				// audited completion before checking the files or queuing again.
				wantRuns := 1
				if affected == 0 {
					wantRuns = 2
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					logs, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{Action: string(model.AuditSettingsFileTTLApply)})
					if err != nil {
						t.Fatal(err)
					}
					if len(logs) == wantRuns {
						if fmt.Sprint(logs[0].Metadata["rows_affected"]) != strconv.Itoa(affected) ||
							fmt.Sprint(logs[0].Metadata["personal_cap_days"]) != strconv.Itoa(tc.personal) {
							t.Fatalf("wrong backfill audit: %+v", logs[0])
						}
						var completed int
						if err := env.DB.Pool.QueryRow(t.Context(), `SELECT run_count FROM background_jobs
							WHERE id = $1 AND lease_owner IS NULL`, repository.FileTTLBackfillJobID).Scan(&completed); err == nil && completed == wantRuns {
							break
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("backfill run %d did not finish", wantRuns)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			getExpiry := func(file *model.File) *time.Time {
				t.Helper()
				var expiry *time.Time
				if err := env.DB.Pool.QueryRow(t.Context(), "SELECT expires_at FROM files WHERE id = $1", file.ID).Scan(&expiry); err != nil {
					t.Fatal(err)
				}
				return expiry
			}
			assertFileTTL(t, getExpiry(personalFile), started, tc.personal)
			if expiry := getExpiry(regularFile); tc.instance > 0 {
				assertFileTTL(t, expiry, started, tc.instance)
			} else if expiry != nil {
				t.Fatalf("uncapped project file gained an expiry: %s", expiry)
			}
		})
	}
}

func TestFileTTLCapAtTusPublicationAndVersionRestore(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.com", "Admin", true)
	project := env.CreateProject(admin, "Versions", "capped-versions")
	root := env.GetRootFolder(project)
	token := env.GetToken(admin)
	base := "/api/v1/projects/" + project.Slug
	original := env.CreateFile(root, admin, "report.txt", []byte("original"))

	replace := httptest.NewRecorder()
	env.Router.ServeHTTP(replace, fileTTLMultipart(t, base+"/files", token, original.Name, "", map[string]string{"conflict_policy": "replace"}))
	env.AssertStatus(replace, http.StatusCreated)
	beforeRestore, err := env.Tree.GetProjectFile(t.Context(), original.ID, project.ID)
	if err != nil || beforeRestore == nil || beforeRestore.ExpiresAt != nil {
		t.Fatalf("loading replacement with the cap off: %+v, %v", beforeRestore, err)
	}

	create := httptest.NewRequest(http.MethodPost, base+"/upload/", nil)
	create.Header.Set("Authorization", "Bearer "+token)
	create.Header.Set("Tus-Resumable", "1.0.0")
	create.Header.Set("Upload-Length", "1")
	create.Header.Set("Upload-Metadata", "filename "+base64.StdEncoding.EncodeToString([]byte("started-before-cap.txt"))+",clear_ttl dHJ1ZQ==")
	session := httptest.NewRecorder()
	env.Router.ServeHTTP(session, create)
	env.AssertStatus(session, http.StatusCreated)

	env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings,
		map[string]int{"max_ttl_days": fileTTLCap, "default_ttl_days": 3}, token), http.StatusOK)

	final := httptest.NewRequest(http.MethodPatch, session.Header().Get("Location"), strings.NewReader("x"))
	final.Header.Set("Authorization", "Bearer "+token)
	final.Header.Set("Tus-Resumable", "1.0.0")
	final.Header.Set("Upload-Offset", "0")
	final.Header.Set("Content-Type", "application/offset+octet-stream")
	received := httptest.NewRecorder()
	env.Router.ServeHTTP(received, final)
	assertTTLCapRejection(t, received)
	if file, err := env.Tree.GetByNameInFolder(t.Context(), root.ID, "started-before-cap.txt"); err != nil || file != nil {
		t.Fatalf("invalid resumable upload published a file: %+v, %v", file, err)
	}

	restoreURL := base + "/files/" + original.ID.String() + "/revisions/" + original.RevisionID.String() + "/restore"
	started := time.Now().UTC()
	restore := env.Request(http.MethodPost, restoreURL, map[string]string{"expected_revision_id": beforeRestore.RevisionID.String()}, token)
	env.AssertStatus(restore, http.StatusOK)
	restored, err := env.Tree.GetProjectFile(t.Context(), original.ID, project.ID)
	if err != nil || restored == nil || restored.RevisionNumber != beforeRestore.RevisionNumber+1 {
		t.Fatalf("restoring a version did not publish it: %+v, %v", restored, err)
	}
	assertFileTTL(t, restored.ExpiresAt, started, fileTTLCap)

	old := env.CreateFile(root, admin, "legacy-expiry.txt", nil)
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = NOW() + interval '30 days' WHERE id = $1", old.ID); err != nil {
		t.Fatal(err)
	}

	page := httptest.NewRequest(http.MethodGet, "/p/"+project.Slug+"/", nil)
	page.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
	rendered := httptest.NewRecorder()
	env.Router.ServeHTTP(rendered, page)
	env.AssertStatus(rendered, http.StatusOK)
	for _, want := range []string{`data-cy="upload-ttl"`, `data-cy="expiry-days"`, "Instance maximum is 10 days"} {
		if !strings.Contains(rendered.Body.String(), want) {
			t.Errorf("server-rendered lifetime controls are missing %q", want)
		}
	}
	for name, want := range map[string]string{"report.txt": "true", old.Name: "false"} {
		_, row, found := strings.Cut(rendered.Body.String(), `data-name="`+name+`"`)
		row, _, _ = strings.Cut(row, "</tr>")
		if !found || !regexp.MustCompile(`openExpiry\([^\n]+,\s*`+want+`\s*\)`).MatchString(row) {
			t.Errorf("wrong server-rendered keep-expiry flag for %s: want %s", name, want)
		}
	}
	if strings.Contains(rendered.Body.String(), "Keep indefinitely") {
		t.Error("the server rendered an indefinite file lifetime option")
	}
}
