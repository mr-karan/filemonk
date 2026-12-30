package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestProjectDefaultLifetimePrecedence(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	owner := env.CreateUser("owner@example.test", "Owner", false)
	outsider := env.CreateUser("outsider@example.test", "Outsider", false)
	adminToken, ownerToken := env.GetToken(admin), env.GetToken(owner)
	project := env.CreateProject(owner, "Lifetimes", "lifetimes")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "parent", &root.ID)
	folder := env.CreateFolder(project, owner, "child", &parent.ID)
	team := env.CreateGroup(admin, "Team")
	path := "/api/v1/projects/" + project.Slug
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE projects SET owner_group_id = $2 WHERE id = $1", project.ID, team.ID); err != nil {
		t.Fatal(err)
	}

	type lifetimeCase struct {
		name                string
		instance, team      int
		project, folder     int
		explicit            string
		withoutCap, withCap int
	}
	cases := []lifetimeCase{
		{"unset", 0, 0, 0, 0, "", 0, 10},
		{"instance", 8, 0, 0, 0, "", 8, 8},
		{"team", 8, 15, 0, 0, "", 15, 10},
		{"project", 8, 4, 12, 0, "", 12, 10},
		{"folder", 8, 4, 12, 5, "", 5, 5},
		{"upload", 8, 4, 12, 5, "2", 2, 2},
	}
	setCap := func(capDays, defaultDays int) {
		t.Helper()
		env.AssertStatus(env.Request(http.MethodPut, fileTTLSettings,
			map[string]int{"max_ttl_days": capDays, "default_ttl_days": defaultDays}, adminToken), http.StatusOK)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setCap(0, tc.instance)
			change := map[string]any{"default_ttl_days": nil}
			if tc.project > 0 {
				change["default_ttl_days"] = tc.project
			}
			env.AssertStatus(env.Request(http.MethodPatch, path, change, ownerToken), http.StatusOK)
			for _, x := range []struct {
				query string
				id    uuid.UUID
				days  int
			}{
				{"UPDATE folders SET default_ttl_days = NULLIF($2, 0) WHERE id = $1", parent.ID, tc.folder},
				{"UPDATE groups SET default_ttl_days = NULLIF($2, 0) WHERE id = $1", team.ID, tc.team},
			} {
				if _, err := env.DB.Pool.Exec(t.Context(), x.query, x.id, x.days); err != nil {
					t.Fatal(err)
				}
			}
			for index, want := range []int{tc.withoutCap, tc.withCap} {
				capDays := index * 10
				setCap(capDays, tc.instance)
				name := fmt.Sprintf("%s-%d.txt", tc.name, capDays)
				started := time.Now()
				req := fileTTLMultipart(t, path+"/files", ownerToken, name, tc.explicit, map[string]string{"folder_id": folder.ID.String()})
				env.AssertStatus(sendStorageRequest(env, req), http.StatusCreated)
				file := storageTestFile(t, env, folder.ID, name)
				if want == 0 {
					if file.ExpiresAt != nil {
						t.Fatalf("got expiry %s without a configured lifetime", file.ExpiresAt)
					}
				} else {
					assertFileTTL(t, file.ExpiresAt, started, want)
				}
			}
		})
	}

	setCap(10, 0)
	for _, token := range []string{adminToken, ownerToken} {
		res := env.Request(http.MethodPatch, path, map[string]int{"default_ttl_days": 11}, token)
		assertStorageLimitError(t, res, http.StatusBadRequest, "10 days")
	}
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]int{"default_ttl_days": 3}, env.GetToken(outsider)), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]int{"default_ttl_days": 3}, adminToken), http.StatusOK)
	page := workspaceSession(env, "/p/"+project.Slug, ownerToken)
	env.AssertStatus(page, http.StatusOK)
	if !strings.Contains(page.Body.String(), `name="days" value="3"`) {
		t.Fatal("project settings did not render the saved lifetime")
	}
}

func TestProjectQuotaDefaultsAndPersonalOverrides(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	owner := env.CreateUser("owner@example.test", "Owner", false)
	adminToken, ownerToken := env.GetToken(admin), env.GetToken(owner)
	team := env.CreateGroup(admin, "Team")
	env.AssertStatus(env.Request(http.MethodPut, "/api/v1/groups/"+team.ID.String()+"/limits", map[string]int{"storage_quota_bytes": 5}, adminToken), http.StatusOK)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{
		"default_project_quota_bytes": 2, "personal_quota_bytes": 8, "personal_workspaces_enabled": true,
	})
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "Member quota override", "storage_quota_bytes": 3,
	}, ownerToken), http.StatusForbidden)
	project := env.CreateProject(owner, "Regular", "regular")
	limits := service.NewLimitsService(env.ProjectRepo, env.Tree, env.Settings, slog.New(slog.DiscardHandler))
	unavailable, cancel := context.WithCancel(t.Context())
	cancel()
	if got := limits.ForProject(unavailable, project.ID).StorageQuotaBytes; got != 2 {
		t.Fatalf("project quota on lookup failure = %d, want instance default 2", got)
	}
	path := "/api/v1/projects/" + project.Slug
	put := func(slug, name string, size int) *httptest.ResponseRecorder {
		t.Helper()
		req := multipartObjectWrite(t, "/api/v1/projects/"+slug+"/files", name, []byte(strings.Repeat("x", size)))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		return sendStorageRequest(env, req)
	}
	assertStorageLimitError(t, put(project.Slug, "instance.txt", 3), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	page := workspaceSession(env, "/admin/projects", adminToken)
	env.AssertStatus(page, http.StatusOK)
	if !strings.Contains(page.Body.String(), `data-cy="inherited-quota">Instance default`) {
		t.Fatal("admin projects page did not label the instance default")
	}
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]uuid.UUID{"owner_group_id": team.ID}, adminToken), http.StatusOK)
	assertStorageLimitError(t, put(project.Slug, "team-limit.txt", 6), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	env.AssertStatus(put(project.Slug, "team-allows.txt", 4), http.StatusCreated)
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]int{"storage_quota_bytes": 10}, adminToken), http.StatusOK)
	env.AssertStatus(put(project.Slug, "project-allows.txt", 6), http.StatusCreated)

	personal := openWorkspace(t, env, ownerToken)
	env.AssertStatus(put(personal.Slug, "personal-default-allows.txt", 3), http.StatusCreated)
	assertStorageLimitError(t, put(personal.Slug, "personal-default-limit.txt", 6), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	userPath := "/api/v1/users/" + owner.ID.String()
	env.AssertStatus(env.Request(http.MethodPatch, userPath, map[string]int{"personal_quota_bytes": 11}, ownerToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPatch, userPath, map[string]int{"personal_quota_bytes": 11}, adminToken), http.StatusOK)
	env.AssertStatus(put(personal.Slug, "personal-override-allows.txt", 6), http.StatusCreated)
	env.AssertStatus(env.Request(http.MethodPatch, userPath, map[string]any{"personal_quota_bytes": nil}, adminToken), http.StatusOK)
	assertStorageLimitError(t, put(personal.Slug, "personal-inherits.txt", 1), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
}

func TestAdminProjectSearchShowsUsageForMatches(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	owner := env.CreateUser("ada@example.test", "Grace", false)
	token := env.GetToken(admin)
	team := env.CreateGroup(admin, "Platform")
	env.CreateProject(admin, "Other", "other")
	project := env.CreateProject(owner, "Reports", "quarterly")
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE groups SET storage_quota_bytes = 8 WHERE id = $1", team.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE projects SET owner_group_id = $2 WHERE id = $1", project.ID, team.ID); err != nil {
		t.Fatal(err)
	}
	env.CreateFile(env.GetRootFolder(project), owner, "data.txt", []byte("1234"))

	for field, query := range map[string]string{
		"name": "report", "slug": "quarter", "owner name": "grace", "owner email": "ada@", "team": "platform",
	} {
		t.Run(field, func(t *testing.T) {
			res := workspaceSession(env, "/admin/projects?q="+query, token)
			env.AssertStatus(res, http.StatusOK)
			body := res.Body.String()
			for _, want := range []string{"<span>(2)</span>", `data-slug="quarterly"`, `data-files="1"`, "4 B of 8 B", "From the team"} {
				if !strings.Contains(body, want) {
					t.Errorf("search %q is missing %q", query, want)
				}
			}
			if strings.Contains(body, `data-slug="other"`) {
				t.Errorf("search %q listed a project that does not match", query)
			}
		})
	}
}

func TestPersonalLifetimeCapAcrossUploadSurfaces(t *testing.T) {
	env := testutil.NewTestEnv(t, func(cfg *config.Config) { cfg.RateLimit.AnonymousUploads = 100 })
	admin := env.CreateUser("admin@example.test", "Admin", true)
	owner := env.CreateUser("owner@example.test", "Owner", false)
	guest := env.CreateUser("guest@example.test", "Guest", false)
	adminToken, ownerToken := env.GetToken(admin), env.GetToken(owner)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_workspaces_enabled": true, "share_allow_upload_links": true})
	assertStorageLimitError(t, env.Request(http.MethodPut, fileTTLSettings, map[string]any{
		"personal_workspaces_enabled": false, "personal_default_ttl_days": 5, "max_ttl_days": 4,
	}, adminToken), http.StatusBadRequest, "4 days")
	project := openWorkspace(t, env, ownerToken)
	fixture := newLimitUploadFixture(t, env, &project, owner, guest)
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE folders SET default_ttl_days = $2 WHERE id = $1", fixture.folder.ID, 21); err != nil {
		t.Fatal(err)
	}
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_max_ttl_days": 7, "max_ttl_days": 9})
	env.AssertStatus(env.Request(http.MethodPatch, fixture.path, map[string]int{"default_ttl_days": 2}, ownerToken), http.StatusForbidden)
	for _, tc := range []struct {
		name   string
		fields map[string]int
		want   string
	}{
		{"personal cap", map[string]int{"personal_default_ttl_days": 8}, "7 days"},
		{"instance cap", map[string]int{"max_ttl_days": 4, "personal_default_ttl_days": 5}, "4 days"},
		{"range", map[string]int{"personal_max_ttl_days": 1_000_000_000}, "year 9999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertStorageLimitError(t, env.Request(http.MethodPut, fileTTLSettings, tc.fields, adminToken), http.StatusBadRequest, tc.want)
		})
	}
	for _, surface := range storageUploadSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			cases := []struct {
				name, explicit string
				wantDays       int
			}{
				{"inherited", "", 7}, {"explicit", "3", 3},
				{"above", "8", 0}, {"zero", "0", 0}, {"clear", "clear", 0},
			}
			refusal := "7 days"
			if surface.name == "grant" || surface.name == "signed-link" || surface.name == "drop" {
				refusal = "unknown field"
				cases[1].wantDays = 0
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					name := surface.name + "-" + tc.name + ".txt"
					started := time.Now()
					response := fixture.upload(t, surface, name, tc.explicit, nil, true)
					if tc.wantDays == 0 {
						assertStorageLimitError(t, response, http.StatusBadRequest, refusal)
						return
					}
					env.AssertStatus(response, surface.success)
					assertFileTTL(t, storageTestFile(t, env, fixture.folder.ID, name).ExpiresAt, started, tc.wantDays)
				})
			}
		})
	}
	page := workspaceSession(env, "/p/"+project.Slug, ownerToken)
	env.AssertStatus(page, http.StatusOK)
	if !strings.Contains(page.Body.String(), "Maximum lifetime is 7 days") || strings.Contains(page.Body.String(), "Keep indefinitely") {
		t.Fatal("personal workspace upload page did not render the effective lifetime cap")
	}
}

func TestUserQuotaAcrossUploadSurfaces(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("admin@example.test", "Admin", true)
	owner := env.CreateUser("owner@example.test", "Owner", false)
	guest := env.CreateUser("guest@example.test", "Guest", false)
	adminToken, ownerToken := env.GetToken(admin), env.GetToken(owner)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_workspaces_enabled": true, "share_allow_upload_links": true})
	project := env.CreateProject(owner, "Project one", "project-one")
	other := env.CreateProject(owner, "Project two", "project-two")
	personal := openWorkspace(t, env, ownerToken)
	fixture := newLimitUploadFixture(t, env, project, owner, guest)
	env.CreateFile(env.GetRootFolder(other), owner, "other.txt", []byte("123"))
	env.CreateFile(env.GetRootFolder(&personal), owner, "personal.txt", []byte("1234"))
	env.CreateFile(fixture.folder, guest, "guest.txt", []byte("1234567"))
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"user_quota_bytes": 7})
	ownerPath := "/api/v1/users/" + owner.ID.String()
	guestPath := "/api/v1/users/" + guest.ID.String()
	env.AssertStatus(env.Request(http.MethodPatch, ownerPath, map[string]int{"storage_quota_bytes": 14}, adminToken), http.StatusOK)

	for _, surface := range storageUploadSurfaces {
		if surface.replace {
			continue
		}
		t.Run(surface.name, func(t *testing.T) {
			if surface.name == "grant" {
				res := fixture.upload(t, surface, "over.txt", "", nil, false)
				assertStorageLimitError(t, res, http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
				return
			}
			if surface.name == "drop" || surface.name == "signed-link" {
				// The guest has ample room. Both requests still belong to the link creator.
				env.AssertStatus(env.Request(http.MethodPatch, guestPath, map[string]int{"storage_quota_bytes": 100}, adminToken), http.StatusOK)
			}
			res := fixture.upload(t, surface, "over.txt", "", nil, false)
			assertStorageLimitError(t, res, http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
		})
	}
	// The source file counts along with both other projects. The same small
	// incoming upload first hits the project quota and then the user quota.
	env.AssertStatus(env.Request(http.MethodPatch, fixture.path, map[string]int{"storage_quota_bytes": 15}, adminToken), http.StatusOK)
	upload := func(name string) *httptest.ResponseRecorder {
		return sendStorageRequest(env, fileTTLMultipart(t, fixture.path+"/files", ownerToken, name, "", nil))
	}
	assertStorageLimitError(t, upload("project-stricter.txt"), http.StatusInsufficientStorage, repository.ErrQuotaExceeded.Error())
	env.AssertStatus(env.Request(http.MethodPatch, fixture.path, map[string]int{"storage_quota_bytes": 40}, adminToken), http.StatusOK)
	assertStorageLimitError(t, upload("user-stricter.txt"), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())

	// The owner cannot replace files uploaded by the guest while the owner's
	// quota is full, even when the guest has room.
	env.AssertStatus(env.Request(http.MethodPatch, guestPath, map[string]int{"storage_quota_bytes": 100}, adminToken), http.StatusOK)
	versions := make(map[string]*model.File)
	for _, surface := range storageUploadSurfaces {
		if surface.replace {
			versions[surface.name] = env.CreateFile(fixture.folder, guest, surface.name+"-version.txt", []byte("old"))
		}
	}
	for _, surface := range storageUploadSurfaces {
		if file := versions[surface.name]; file != nil {
			t.Run(surface.name+"-limited", func(t *testing.T) {
				res := fixture.upload(t, surface, file.Name, "", file, false)
				assertStorageLimitError(t, res, http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
			})
		}
	}
	env.AssertStatus(env.Request(http.MethodPatch, ownerPath, map[string]int{"storage_quota_bytes": 21}, adminToken), http.StatusOK)
	env.AssertStatus(fixture.upload(t, limitUploadSurface{name: "multipart-version"}, versions["multipart-version"].Name, "", versions["multipart-version"], true), http.StatusCreated)
	stats, err := env.UserRepo.StorageStats(t.Context(), []uuid.UUID{owner.ID, guest.ID})
	if err != nil || stats[owner.ID].StorageUsed != 21 || stats[guest.ID].StorageUsed != 19 {
		t.Fatalf("uploader usage after replacement = %+v, %v", stats, err)
	}

	env.AssertStatus(env.Request(http.MethodPatch, ownerPath, map[string]any{"storage_quota_bytes": nil}, adminToken), http.StatusOK)
	me := env.Request(http.MethodGet, "/api/v1/users/me", nil, ownerToken)
	env.AssertStatus(me, http.StatusOK)
	var result struct{ Data repository.UserStorageStats }
	if err := json.Unmarshal(me.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.StorageUsed != 21 || result.Data.EffectiveStorageQuotaBytes != 7 {
		t.Fatalf("storage totals = %+v, want 21 used and a quota of 7", result.Data)
	}
	for _, check := range []struct{ url, token, content string }{
		{"/account", ownerToken, "21 B used"},
		{"/admin/users", adminToken, "21 B of 7 B"},
		{"/admin/users", adminToken, `data-cy="user-quota-unit"`},
		{"/admin/users", adminToken, `x-if="!quotaUser.isServiceAccount"`},
		{"/admin/settings/files", adminToken, "personal-max-ttl"},
		{"/admin/settings/files", adminToken, `data-cy="default-project-quota-unit"`},
	} {
		page := workspaceSession(env, check.url, check.token)
		env.AssertStatus(page, http.StatusOK)
		if !strings.Contains(page.Body.String(), check.content) {
			t.Errorf("%s did not render %q", check.url, check.content)
		}
	}
}

func TestUserQuotaReservesAcrossProjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.test", "Owner", true)
	token := env.GetToken(owner)
	one := env.CreateProject(owner, "One", "one")
	two := env.CreateProject(owner, "Two", "two")
	saveWorkspaceSettings(t, env, token, map[string]any{"user_quota_bytes": 10})
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	var writers sync.WaitGroup
	for _, p := range []*model.Project{one, two} {
		writers.Go(func() {
			<-start
			responses <- sendStorageRequest(env, limitTUSStart("/api/v1/projects/"+p.Slug, token, map[string]string{"filename": "racer.txt"}))
		})
	}
	close(start)
	writers.Wait()
	close(responses)
	var location string
	for res := range responses {
		if res.Code == http.StatusCreated && location == "" {
			location = res.Header().Get("Location")
			continue
		}
		assertStorageLimitError(t, res, http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
	}
	if location == "" {
		t.Fatal("neither upload could reserve quota")
	}
	other := one
	if strings.Contains(location, "/"+one.Slug+"/") {
		other = two
	}
	req := fileTTLMultipart(t, "/api/v1/projects/"+other.Slug+"/files", token, "while-reserved.txt", "", nil)
	assertStorageLimitError(t, sendStorageRequest(env, req), http.StatusInsufficientStorage, repository.ErrUserQuotaExceeded.Error())
	env.AssertStatus(sendStorageRequest(env, limitTUSPatch(location, token, 0, "content")), http.StatusNoContent)
	stats, err := env.UserRepo.StorageStats(t.Context(), []uuid.UUID{owner.ID})
	if err != nil || stats[owner.ID].StorageUsed != 7 {
		t.Fatalf("usage after publishing = %+v, %v", stats, err)
	}
}

type limitUploadSurface struct {
	name    string
	replace bool
	success int
}

var storageUploadSurfaces = []limitUploadSurface{
	{"tus", false, http.StatusNoContent}, {"tus-version", true, http.StatusNoContent},
	{"multipart", false, http.StatusCreated}, {"multipart-version", true, http.StatusCreated},
	{"dav-put", false, http.StatusCreated}, {"dav-put-version", true, http.StatusNoContent},
	{"dav-copy", false, http.StatusCreated}, {"dav-copy-version", true, http.StatusNoContent},
	{"grant", false, http.StatusCreated}, {"signed-link", false, http.StatusCreated}, {"drop", false, http.StatusCreated},
}

type limitUploadFixture struct {
	env                                                      *testutil.TestEnv
	path, dav, ownerToken, guestToken, ownerEmail, pat, link string
	folder                                                   *model.Folder
	source                                                   *model.File
	owner                                                    *model.User
}

func newLimitUploadFixture(t *testing.T, env *testutil.TestEnv, project *model.Project, owner, guest *model.User) limitUploadFixture {
	t.Helper()
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "uploads", &root.ID)
	fixture := limitUploadFixture{
		env: env, owner: owner, ownerEmail: owner.Email, folder: folder,
		ownerToken: env.GetToken(owner), guestToken: env.GetToken(guest),
		path: "/api/v1/projects/" + project.Slug, dav: "/dav/" + project.Slug,
		pat: workspacePAT(t, env, owner, false), source: env.CreateFile(root, owner, "source.txt", []byte("content")),
	}
	fixture.link = createFolderLink(t, env, fixture.path+"/share-links", fixture.ownerToken, folder.ID, true)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceID: folder.ID, ResourceType: model.ResourceTypeFolder,
		SubjectType: model.ShareSubjectUser, SubjectID: guest.ID, Role: model.RoleUploader, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (f limitUploadFixture) upload(t *testing.T, surface limitUploadSurface, name, ttl string, existing *model.File, publish bool) *httptest.ResponseRecorder {
	t.Helper()
	if surface.replace && existing == nil {
		existing = f.env.CreateFile(f.folder, f.owner, name, []byte("old"))
	}
	switch surface.name {
	case "tus", "tus-version":
		fields := map[string]string{"filename": name, "folder_id": f.folder.ID.String()}
		if ttl == "clear" {
			fields["clear_ttl"] = "true"
		} else if ttl != "" {
			fields["ttl_days"] = ttl
		}
		if existing != nil {
			fields["conflict_policy"] = "replace"
			fields["replace_file_id"] = existing.ID.String()
			fields["expected_revision_id"] = existing.RevisionID.String()
		}
		res := sendStorageRequest(f.env, limitTUSStart(f.path, f.ownerToken, fields))
		if res.Code != http.StatusCreated || !publish {
			return res
		}
		return sendStorageRequest(f.env, limitTUSPatch(res.Header().Get("Location"), f.ownerToken, 0, "content"))
	case "dav-put", "dav-put-version", "dav-copy", "dav-copy-version":
		target := f.dav + f.folder.Path + "/" + name
		req := httptest.NewRequest(http.MethodPut, target, strings.NewReader("content"))
		if strings.HasPrefix(surface.name, "dav-copy") {
			req = httptest.NewRequest("COPY", f.dav+"/"+f.source.Name, nil)
			req.Header.Set("Destination", target)
		}
		req.SetBasicAuth(f.ownerEmail, f.pat)
		if ttl == "clear" {
			req.Header.Set("X-File-Clear-TTL", "true")
		} else {
			req.Header.Set("X-File-TTL-Days", ttl)
		}
		return sendStorageRequest(f.env, req)
	case "grant":
		return sendStorageRequest(f.env, fileTTLMultipart(t, "/api/v1/shared/folders/"+f.folder.ID.String()+"/files", f.guestToken, name, ttl, nil))
	case "signed-link":
		return sendStorageRequest(f.env, fileTTLMultipart(t, "/api/v1/s/"+f.link+"/upload", f.guestToken, name, ttl, nil))
	case "drop":
		return sendStorageRequest(f.env, fileTTLMultipart(t, "/api/v1/s/"+f.link+"/upload", "", name, ttl, nil))
	default:
		fields := map[string]string{"folder_id": f.folder.ID.String()}
		if existing != nil {
			fields["conflict_policy"] = "replace"
		}
		return sendStorageRequest(f.env, fileTTLMultipart(t, f.path+"/files", f.ownerToken, name, ttl, fields))
	}
}

func limitTUSStart(path, token string, fields map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path+"/upload/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(len("content")))
	req.Header.Set("Upload-Metadata", tusMetadata(fields))
	return req
}

func limitTUSPatch(location, token string, offset int, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPatch, location, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", strconv.Itoa(offset))
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	return req
}

func sendStorageRequest(env *testutil.TestEnv, req *http.Request) *httptest.ResponseRecorder {
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	return res
}

func assertStorageLimitError(t *testing.T, res *httptest.ResponseRecorder, status int, detail string) {
	t.Helper()
	if res.Code != status || !strings.Contains(res.Body.String(), detail) {
		t.Fatalf("response = %d %s, want %d with %q", res.Code, res.Body.String(), status, detail)
	}
}

func storageTestFile(t *testing.T, env *testutil.TestEnv, folderID uuid.UUID, name string) *model.File {
	t.Helper()
	file, err := env.Tree.GetByNameInFolder(t.Context(), folderID, name)
	if err != nil || file == nil {
		t.Fatalf("file %q: %v, %v", name, file, err)
	}
	return file
}
