package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const personalWorkspaceAPI = "/api/v1/personal-workspace"
const adminPersonalWorkspaceAPI = "/api/v1/admin/personal-workspaces"

func saveWorkspaceSettings(t *testing.T, env *testutil.TestEnv, adminToken string, settings map[string]any) {
	t.Helper()
	res := env.Request(http.MethodPut, "/api/v1/admin/settings", settings, adminToken)
	if res.Code != http.StatusOK {
		t.Fatalf("save settings returned %d: %s", res.Code, res.Body.String())
	}
}

func openWorkspace(t *testing.T, env *testutil.TestEnv, token string) model.Project {
	t.Helper()
	res := env.Request(http.MethodPost, personalWorkspaceAPI, nil, token)
	if res.Code != http.StatusOK {
		t.Fatalf("open workspace returned %d: %s", res.Code, res.Body.String())
	}
	var response struct{ Data model.Project }
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.Data
}

func workspaceSession(env *testutil.TestEnv, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	return res
}

func workspaceDAV(env *testutil.TestEnv, method, path, email, pat string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.SetBasicAuth(email, pat)
	req.Header.Set("Depth", "1")
	res := httptest.NewRecorder()
	env.Router.ServeHTTP(res, req)
	return res
}

func workspacePAT(t *testing.T, env *testutil.TestEnv, user *model.User, admin bool) string {
	t.Helper()
	_, raw, err := env.PATRepo.Create(t.Context(), user.ID, "Workspace access", nil, model.PATScope{Admin: admin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertWorkspaceDenied(t *testing.T, path string, res *httptest.ResponseRecorder) {
	t.Helper()
	if res.Code != http.StatusForbidden && res.Code != http.StatusNotFound {
		t.Errorf("%s returned %d, want 403 or 404: %s", path, res.Code, res.Body.String())
	}
}

func TestPersonalWorkspaceToggleAndConcurrentFirstVisits(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("workspace-admin@example.com", "Workspace admin", true)
	owner := env.CreateUser("workspace-owner@example.com", "Owner", false)
	other := env.CreateUser("workspace-other@example.com", "Other", false)
	adminToken, ownerToken, otherToken := env.GetToken(admin), env.GetToken(owner), env.GetToken(other)
	const nav = `data-cy="nav-my-files"`

	workspaceCount := func() int {
		t.Helper()
		var count int
		if err := env.DB.Pool.QueryRow(t.Context(), "SELECT count(*) FROM projects WHERE personal_owner_id IS NOT NULL").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	assertNav := func(token string, visible bool) {
		t.Helper()
		res := workspaceSession(env, "/", token)
		env.AssertStatus(res, http.StatusOK)
		if strings.Contains(res.Body.String(), nav) != visible {
			t.Errorf("My files visibility differs from %t", visible)
		}
	}

	assertNav(ownerToken, false)
	env.AssertStatus(workspaceSession(env, "/my-files", ownerToken), http.StatusNotFound)
	env.AssertStatus(env.Request(http.MethodPost, personalWorkspaceAPI, nil, ownerToken), http.StatusNotFound)
	if count := workspaceCount(); count != 0 {
		t.Fatalf("disabled feature created %d workspaces", count)
	}
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_workspaces_enabled": true})
	assertNav(ownerToken, true)

	const requests = 16
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, requests)
	var group sync.WaitGroup
	for range requests {
		group.Go(func() {
			<-start
			results <- workspaceSession(env, "/my-files", ownerToken)
		})
	}
	close(start)
	group.Wait()
	close(results)
	var path string
	for res := range results {
		env.AssertStatus(res, http.StatusSeeOther)
		location := res.Header().Get("Location")
		if path != "" && path != location {
			t.Errorf("first visits opened different paths: %s and %s", path, location)
		}
		path = location
	}
	project := openWorkspace(t, env, ownerToken)
	if project.Name != "My files" || project.PersonalOwnerID == nil || *project.PersonalOwnerID != owner.ID ||
		path != "/p/"+project.Slug || !strings.Contains(project.Slug, owner.ID.String()) || strings.Contains(project.Slug, owner.Email) {
		t.Fatalf("unexpected personal workspace: %+v, path %q", project, path)
	}
	if count := workspaceCount(); count != 1 {
		t.Errorf("concurrent first visits created %d workspaces", count)
	}

	svc, err := env.UserRepo.CreateServiceAccount(t.Context(), "Automation", "automation@service.filemonk.local", nil)
	if err != nil {
		t.Fatal(err)
	}
	pat := workspacePAT(t, env, svc, false)
	env.AssertStatus(env.Request(http.MethodPost, personalWorkspaceAPI, nil, pat), http.StatusNotFound)
	assertNav(env.GetToken(svc), false)

	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_workspaces_enabled": false})
	assertNav(ownerToken, false)
	env.AssertStatus(workspaceSession(env, path, ownerToken), http.StatusOK)
	if existing := openWorkspace(t, env, ownerToken); existing.ID != project.ID {
		t.Errorf("disabling creation changed the existing workspace: %s", existing.ID)
	}
	env.AssertStatus(workspaceSession(env, "/my-files", otherToken), http.StatusNotFound)
	if count := workspaceCount(); count != 1 {
		t.Errorf("workspace count after disabling is %d, want 1", count)
	}
}

func TestPersonalWorkspaceContentRequiresOwnershipOrExplicitShare(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("private-owner@example.com", "Private owner", false)
	stranger := env.CreateUser("private-stranger@example.com", "Stranger", false)
	member := env.CreateUser("private-member@example.com", "Team member", false)
	admin := env.CreateUser("private-admin@example.com", "Administrator", true)
	ownerToken, adminToken := env.GetToken(owner), env.GetToken(admin)
	adminPAT := workspacePAT(t, env, admin, true)
	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/admin/settings", nil, adminPAT), http.StatusOK)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{"personal_workspaces_enabled": true, "personal_quota_bytes": 1024})
	project := openWorkspace(t, env, ownerToken)
	team := env.CreateGroup(owner, "Private workspace test team")
	env.AddGroupMember(team.ID, owner.ID)
	env.AddGroupMember(team.ID, member.ID)
	regular := env.CreateProject(owner, "Team project", "team-project")
	env.GrantTeamAccess(regular.ID, team.ID, model.RoleViewer)

	root := env.GetRootFolder(&project)
	folder := env.CreateFolder(&project, owner, "private-folder", &root.ID)
	file := env.CreateFile(folder, owner, "private-document.txt", []byte("private content"))
	path := "/api/v1/projects/" + project.Slug
	webPath := "/p/" + project.Slug
	folderPath := "/folders/" + folder.ID.String()
	filePath := "/files/" + file.ID.String()
	zip := "/download-zip?item=folder:" + folder.ID.String()

	env.AssertStatus(env.Request(http.MethodGet, path+filePath+"/download", nil, ownerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, path+zip, nil, ownerToken), http.StatusOK)
	ownerPAT := workspacePAT(t, env, owner, false)
	replacement := []byte("updated bytes")
	env.AssertStatus(davPut(t, env, project.Slug, folder.Name+"/"+file.Name, owner.Email, ownerPAT, replacement), http.StatusNoContent)
	revisions, err := env.Tree.Revisions(t.Context(), project.ID, file.ID)
	if err != nil || len(revisions) != 2 {
		t.Fatalf("list versions: %v, %v", revisions, err)
	}
	revisionRoute := filePath + "/revisions/" + revisions[1].ID.String() + "/download"
	env.AssertStatus(env.Request(http.MethodGet, path+revisionRoute, nil, ownerToken), http.StatusOK)
	davRoot := "/dav/" + project.Slug + "/"
	davFile := davRoot + folder.Name + "/" + file.Name
	env.AssertStatus(workspaceDAV(env, "PROPFIND", davRoot, owner.Email, ownerPAT), http.StatusMultiStatus)
	env.AssertStatus(workspaceDAV(env, http.MethodGet, davFile, owner.Email, ownerPAT), http.StatusOK)
	env.AuditService.Stop()
	for _, auditPath := range []string{path + "/audit", webPath + "/audit", path + filePath + "/activity"} {
		res := workspaceSession(env, auditPath, ownerToken)
		env.AssertStatus(res, http.StatusOK)
		if !strings.Contains(res.Body.String(), file.Name) {
			t.Errorf("owner audit at %s omitted the file name", auditPath)
		}
	}

	apiContent := []string{
		path, path + "/folders", path + "/folders/tree", path + folderPath,
		path + filePath, path + filePath + "/download", path + filePath + "/activity",
		path + filePath + "/revisions", path + revisionRoute,
		path + "/search?q=private", path + "/search/uploaders?q=private",
		path + zip, path + "/audit", path + "/trash", path + "/shares?resource_type=file&resource_id=" + file.ID.String(),
		path + "/share-links",
		"/api/v1/shared" + filePath, "/api/v1/shared" + filePath + "/download",
		"/api/v1/shared" + folderPath, "/api/v1/shared" + zip,
	}
	htmlContent := []string{webPath, webPath + folderPath, webPath + "/audit", webPath + "/trash", webPath + filePath + "/versions", "/shared" + folderPath}
	for _, user := range []*model.User{stranger, member, admin} {
		t.Run(user.Name, func(t *testing.T) {
			token := env.GetToken(user)
			pat := workspacePAT(t, env, user, user.IsAdmin)
			for _, route := range apiContent {
				assertWorkspaceDenied(t, route, workspaceSession(env, route, token))
				assertWorkspaceDenied(t, route, env.Request(http.MethodGet, route, nil, pat))
			}
			for _, route := range htmlContent {
				assertWorkspaceDenied(t, route, workspaceSession(env, route, token))
			}
			assertWorkspaceDenied(t, davRoot, workspaceDAV(env, "PROPFIND", davRoot, user.Email, pat))
			assertWorkspaceDenied(t, davFile, workspaceDAV(env, http.MethodGet, davFile, user.Email, pat))
			for _, list := range []*httptest.ResponseRecorder{
				env.Request(http.MethodGet, "/api/v1/projects", nil, token),
				workspaceSession(env, "/", token),
			} {
				env.AssertStatus(list, http.StatusOK)
				if strings.Contains(list.Body.String(), project.Slug) {
					t.Error("personal workspace appeared in another user's project list")
				}
			}
		})
	}

	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]string{"name": "Renamed"}, ownerToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPatch, path, map[string]uuid.UUID{"owner_group_id": team.ID}, ownerToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodDelete, path, nil, ownerToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodPost, path+"/members", map[string]any{"user_id": member.ID, "role": "viewer"}, ownerToken), http.StatusForbidden)
	groupPath := "/api/v1/groups/" + team.ID.String() + "/projects"
	env.AssertStatus(env.Request(http.MethodPost, groupPath, map[string]any{"project_id": project.ID, "role": "viewer"}, adminToken), http.StatusNotFound)
	groupPage := workspaceSession(env, "/admin/groups/"+team.ID.String(), adminToken)
	env.AssertStatus(groupPage, http.StatusOK)
	if strings.Contains(groupPage.Body.String(), project.Slug) || strings.Contains(groupPage.Body.String(), project.ID.String()) {
		t.Error("personal workspace appeared in the team project picker")
	}

	adminPage := workspaceSession(env, "/admin/personal-workspaces", adminToken)
	env.AssertStatus(adminPage, http.StatusOK)
	for _, expected := range []string{owner.Email, `data-cy="admin-personal-workspaces"`, `data-name="Private owner"`} {
		if !strings.Contains(adminPage.Body.String(), expected) {
			t.Errorf("admin workspace view omitted %q", expected)
		}
	}
	env.AssertStatus(env.Request(http.MethodGet, adminPersonalWorkspaceAPI, nil, ownerToken), http.StatusForbidden)
	adminList := env.Request(http.MethodGet, adminPersonalWorkspaceAPI, nil, adminPAT)
	env.AssertStatus(adminList, http.StatusOK)
	var listed struct {
		Data []repository.PersonalWorkspaceSummary
	}
	if err := json.Unmarshal(adminList.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if rows := listed.Data; len(rows) != 1 || rows[0].OwnerID != owner.ID ||
		rows[0].FileCount != 1 || rows[0].StorageUsed != file.SizeBytes+int64(len(replacement)) || rows[0].QuotaBytes != 1024 {
		t.Errorf("admin workspace metadata = %+v", rows)
	}

	auditEvents, _, err := env.AuditRepo.List(t.Context(), repository.AuditQuery{ProjectID: &project.ID})
	if err != nil || len(auditEvents) == 0 {
		t.Fatalf("read personal workspace events: %d rows, %v", len(auditEvents), err)
	}
	for _, event := range auditEvents {
		if !event.Current.PersonalRedacted || len(event.Metadata) != 0 ||
			event.Current.ResourceName != "" || event.Current.ResourcePath != "" || event.Current.ProjectSlug != "" {
			t.Error("the default audit query exposed personal workspace details")
		}
	}
	for route, label := range map[string]string{"/admin/audit": "Personal workspace", "/admin/audit/export": "My files"} {
		res := workspaceSession(env, route, adminToken)
		env.AssertStatus(res, http.StatusOK)
		body := res.Body.String()
		if strings.Contains(body, file.Name) || strings.Contains(body, folder.Name) || strings.Contains(body, project.Slug) ||
			strings.Contains(body, `>Deleted</span>`) || !strings.Contains(body, label) {
			t.Errorf("%s exposed personal details, mislabeled the workspace as deleted, or omitted its event", route)
		}
	}
	adminWorkspace := openWorkspace(t, env, adminToken)
	env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/projects/"+adminWorkspace.Slug, nil, adminToken), http.StatusForbidden)
	env.AssertStatus(env.Request(http.MethodDelete, adminPersonalWorkspaceAPI+"/"+adminWorkspace.ID.String(), nil, adminToken), http.StatusForbidden)

	if err := env.ProjectRepo.DeleteWithCleanup(t.Context(), project.ID, nil); !errors.Is(err, repository.ErrProjectNotFound) {
		t.Fatalf("regular project deletion returned %v, want ErrProjectNotFound", err)
	}
	env.DrainObjectDeletions(t)
	env.AssertStatus(env.Request(http.MethodGet, path+filePath+"/download", nil, ownerToken), http.StatusOK)

	adminDelete := adminPersonalWorkspaceAPI + "/" + project.ID.String()
	env.AssertStatus(env.Request(http.MethodDelete, adminDelete, nil, adminPAT), http.StatusNoContent)
	assertWorkspaceDenied(t, path+filePath, env.Request(http.MethodGet, path+filePath, nil, ownerToken))
	env.AssertStatus(env.Request(http.MethodPost, personalWorkspaceAPI, nil, ownerToken), http.StatusNotFound)
}

func TestPersonalWorkspaceUploadLifetimes(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("lifetime-admin@example.com", "Admin", true)
	owner := env.CreateUser("lifetime-owner@example.com", "Owner", false)
	guest := env.CreateUser("lifetime-guest@example.com", "Guest", false)
	adminToken, ownerToken, guestToken := env.GetToken(admin), env.GetToken(owner), env.GetToken(guest)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{
		"personal_workspaces_enabled": true, "personal_default_ttl_days": 3, "max_ttl_days": 5,
		"share_allow_upload_links": true,
	})
	project := openWorkspace(t, env, ownerToken)
	root := env.GetRootFolder(&project)
	folder := env.CreateFolder(&project, owner, "uploads", &root.ID)
	path := "/api/v1/projects/" + project.Slug
	grant := env.Request(http.MethodPost, path+"/shares", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID, "role": "uploader",
		"subjects": []map[string]any{{"type": "user", "id": guest.ID}},
	}, ownerToken)
	env.AssertStatus(grant, http.StatusCreated)
	drop := createFolderLink(t, env, path+"/share-links", ownerToken, folder.ID, true)

	getFile := func(name string) *model.File {
		t.Helper()
		file, err := env.Tree.GetByNameInFolder(t.Context(), folder.ID, name)
		if err != nil || file == nil {
			t.Fatalf("load %s: %v, %v", name, file, err)
		}
		return file
	}
	upload := func(endpoint, token, name, ttl string, fields map[string]string) *model.File {
		t.Helper()
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, fileTTLMultipart(t, endpoint, token, name, ttl, fields))
		env.AssertStatus(res, http.StatusCreated)
		return getFile(name)
	}

	name := "owner.txt"
	fields := map[string]string{"folder_id": folder.ID.String()}
	started := time.Now().UTC()
	file := upload(path+"/files", ownerToken, name, "", fields)
	assertFileTTL(t, file.ExpiresAt, started, 3)
	metadata := path + "/files/" + file.ID.String() + "/metadata"
	started = time.Now().UTC()
	env.AssertStatus(env.Request(http.MethodPatch, metadata, map[string]int{"ttl_days": 4}, ownerToken), http.StatusOK)
	file = getFile(name)
	assertFileTTL(t, file.ExpiresAt, started, 4)

	fields["conflict_policy"] = "replace"
	repeated := httptest.NewRecorder()
	env.Router.ServeHTTP(repeated, fileTTLMultipart(t, path+"/files", ownerToken, name, "", fields))
	env.AssertStatus(repeated, http.StatusOK)
	version := getFile(name)
	if version.RevisionID != file.RevisionID || version.ExpiresAt == nil || !version.ExpiresAt.Equal(*file.ExpiresAt) {
		t.Fatalf("the same content should keep the version and its expiry: %+v", version)
	}
	started = time.Now().UTC()
	shorter := upload(path+"/files", ownerToken, name, "2", fields)
	assertFileTTL(t, shorter.ExpiresAt, started, 2)

	saveWorkspaceSettings(t, env, adminToken, map[string]any{
		"personal_workspaces_enabled": false, "max_ttl_days": 2, "personal_default_ttl_days": 2,
	})
	started = time.Now().UTC()
	sharedFile := upload("/api/v1/shared/folders/"+folder.ID.String()+"/files", guestToken, "shared.txt", "", nil)
	assertFileTTL(t, sharedFile.ExpiresAt, started, 2)
	started = time.Now().UTC()
	droppedFile := upload("/api/v1/s/"+drop+"/upload", "", "drop.txt", "", nil)
	assertFileTTL(t, droppedFile.ExpiresAt, started, 2)
}

func TestPersonalWorkspaceOffboardingRetainsDataAndSuspendsShares(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("offboarding-admin@example.com", "Admin", true)
	owner := env.CreateUser("offboarding-owner@example.com", "Owner", false)
	grantee := env.CreateUser("offboarding-recipient@example.com", "Recipient", false)
	adminToken, ownerToken, granteeToken := env.GetToken(admin), env.GetToken(owner), env.GetToken(grantee)
	invalid := env.Request(http.MethodPut, "/api/v1/admin/settings", map[string]any{
		"personal_workspaces_enabled": true, "personal_default_ttl_days": 3, "max_ttl_days": 2,
	}, adminToken)
	env.AssertStatus(invalid, http.StatusBadRequest)
	saveWorkspaceSettings(t, env, adminToken, map[string]any{
		"personal_workspaces_enabled": true, "personal_quota_bytes": 12,
		"personal_default_ttl_days": 1, "max_ttl_days": 2, "trash_retention_days": 30,
	})
	project := openWorkspace(t, env, ownerToken)
	path := "/api/v1/projects/" + project.Slug
	root := env.GetRootFolder(&project)
	folder := env.CreateFolder(&project, owner, "handover", &root.ID)
	ownerPAT := workspacePAT(t, env, owner, false)
	env.AssertStatus(davPut(t, env, project.Slug, "handover/data.txt", owner.Email, ownerPAT, []byte("data")), http.StatusCreated)
	children, err := env.Tree.ListByFolder(t.Context(), folder.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("list uploaded file: %v, %v", children, err)
	}
	file := children[0]
	if file.ExpiresAt == nil || time.Until(*file.ExpiresAt) < 23*time.Hour || time.Until(*file.ExpiresAt) > 25*time.Hour {
		t.Errorf("personal default TTL = %v, want one day", file.ExpiresAt)
	}
	if res := davPut(t, env, project.Slug, "over-quota.txt", owner.Email, ownerPAT, []byte("too much data")); res.Code != http.StatusInsufficientStorage {
		t.Errorf("over-quota WebDAV upload = %d: %s", res.Code, res.Body.String())
	}

	grant := env.Request(http.MethodPost, path+"/shares", map[string]any{
		"resource_type": "folder", "resource_id": folder.ID, "role": "viewer",
		"subjects": []map[string]any{{"type": "user", "id": grantee.ID}},
	}, ownerToken)
	env.AssertStatus(grant, http.StatusCreated)
	link := createFolderLink(t, env, path+"/share-links", ownerToken, folder.ID, false)
	shared := "/api/v1/shared/files/" + file.ID.String() + "/download"
	public := "/api/v1/s/" + link
	assertShared := func(enabled bool) {
		t.Helper()
		req := env.Request(http.MethodGet, shared, nil, granteeToken)
		pub := env.Request(http.MethodGet, public, nil, "")
		download := env.Request(http.MethodGet, public+"/download", nil, "")
		page := workspaceSession(env, "/s/"+link, "")
		if enabled {
			env.AssertStatus(req, http.StatusOK)
			env.AssertStatus(pub, http.StatusOK)
			env.AssertStatus(download, http.StatusOK)
			env.AssertStatus(page, http.StatusOK)
			return
		}
		assertWorkspaceDenied(t, shared, req)
		assertWorkspaceDenied(t, public, pub)
		assertWorkspaceDenied(t, public+"/download", download)
		assertWorkspaceDenied(t, "/s/"+link, page)
	}
	assertShared(true)

	accountPath := "/api/v1/users/" + owner.ID.String()
	setActive := func(active bool) {
		t.Helper()
		env.AssertStatus(env.Request(http.MethodPut, accountPath+"/activation", map[string]bool{"active": active}, adminToken), http.StatusOK)
	}
	setActive(false)
	env.AssertStatus(env.Request(http.MethodGet, path+"/folders", nil, ownerToken), http.StatusUnauthorized)
	env.AssertStatus(workspaceDAV(env, "PROPFIND", "/dav/"+project.Slug+"/", owner.Email, ownerPAT), http.StatusUnauthorized)
	assertShared(false)

	reaper := jobs.NewTTLReaperJob(env.Tree, env.Settings.TrashRetentionDays, slog.New(slog.DiscardHandler))
	runReaper := func() {
		t.Helper()
		if _, err := reaper.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = now() - interval '1 hour' WHERE id = $1", file.ID); err != nil {
		t.Fatal(err)
	}
	runReaper()
	var trashed bool
	if err := env.DB.Pool.QueryRow(t.Context(), "SELECT deleted_at IS NOT NULL FROM files WHERE id = $1", file.ID).Scan(&trashed); err != nil || trashed {
		t.Fatalf("frozen file moved to trash: %t, %v", trashed, err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET expires_at = now() + interval '1 hour' WHERE id = $1", file.ID); err != nil {
		t.Fatal(err)
	}

	setActive(true)
	assertShared(true)
	setActive(false)
	env.AssertStatus(env.Request(http.MethodDelete, accountPath, nil, adminToken), http.StatusNoContent)
	assertShared(false)
	if user, err := env.UserRepo.GetByID(t.Context(), owner.ID); err != nil || user != nil {
		t.Fatalf("deleted account is still active: %v, %v", user, err)
	}
	if err := env.DB.Pool.QueryRow(t.Context(), "SELECT deleted_at IS NOT NULL FROM files WHERE id = $1", file.ID).Scan(&trashed); err != nil || !trashed {
		t.Fatalf("file did not move to retention trash: %t, %v", trashed, err)
	}

	backend := env.StorageManager.GetBackendForProject(&project)
	runReaper()
	env.DrainObjectDeletions(t)
	if exists, err := backend.Exists(t.Context(), file.StorageKey); err != nil || !exists {
		t.Fatalf("object removed before retention: %t, %v", exists, err)
	}
	if existing, err := env.ProjectRepo.GetByID(t.Context(), project.ID); err != nil || existing == nil {
		t.Fatalf("project removed before retention: %v, %v", existing, err)
	}
	statements := []string{
		"UPDATE projects SET personal_retired_at = now() - interval '31 days' WHERE id = $1",
		"UPDATE folders SET deleted_at = now() - interval '31 days' WHERE project_id = $1 AND parent_id IS NULL",
	}
	for _, query := range statements {
		if _, err := env.DB.Pool.Exec(t.Context(), query, project.ID); err != nil {
			t.Fatal(err)
		}
	}
	runReaper()
	env.DrainObjectDeletions(t)
	if existing, err := env.ProjectRepo.GetByID(t.Context(), project.ID); err != nil || existing != nil {
		t.Errorf("project survived retention: %v, %v", existing, err)
	}
	if exists, err := backend.Exists(t.Context(), file.StorageKey); err != nil || exists {
		t.Errorf("object survived retention: %t, %v", exists, err)
	}

	env.AuditService.Stop()
	res := workspaceSession(env, "/admin/audit/export", adminToken)
	env.AssertStatus(res, http.StatusOK)
	if body := res.Body.String(); strings.Contains(body, file.Name) || strings.Contains(body, folder.Name) || !strings.Contains(body, "My files") {
		t.Error("audit export exposed private names or lost the workspace history after purge")
	}
}

func TestPersonalWorkspaceProjectListAndRoleAssignment(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("workspace-list-admin@example.test", "Admin", true)
	owner := env.CreateUser("workspace-list-owner@example.test", "Owner", false)
	token := env.GetToken(admin)
	saveWorkspaceSettings(t, env, token, map[string]any{"personal_workspaces_enabled": true})
	workspace := openWorkspace(t, env, token)
	principal := authorization.PrincipalFromUser(admin)
	for _, action := range []authorization.Action{
		authorization.ActionProjectDelete, authorization.ActionMemberManage, authorization.ActionProjectUpdate,
	} {
		allowed, err := env.Authorizer.CanAssignRole(t.Context(), principal, workspace.ID, []string{string(action)})
		if allowed || err != nil {
			t.Errorf("assigning %s in a personal workspace: allowed=%t, err=%v", action, allowed, err)
		}
	}
	allowed, err := env.Authorizer.CanAssignRole(t.Context(), principal, workspace.ID, []string{string(authorization.ActionFileDownload)})
	if !allowed || err != nil {
		t.Errorf("assigning file download in an owned workspace: allowed=%t, err=%v", allowed, err)
	}

	missing := uuid.New()
	perms, err := env.Authorizer.ProjectListCapabilities(t.Context(), principal, []uuid.UUID{missing})
	if err != nil || perms[missing] != (authorization.Capabilities{}) {
		t.Errorf("missing project got capabilities %+v, err=%v", perms[missing], err)
	}

	const navStart = `<ul aria-labelledby="nav-projects-label">`
	for i := 1; i <= 21; i++ {
		env.CreateProject(owner, fmt.Sprintf("Regular project %02d", i), fmt.Sprintf("regular-%02d", i))
	}
	res := workspaceSession(env, "/", token)
	env.AssertStatus(res, http.StatusOK)
	body := res.Body.String()
	_, sidebar, ok := strings.Cut(body, navStart)
	if !ok {
		t.Fatal("project sidebar is missing")
	}
	sidebar, _, _ = strings.Cut(sidebar, "</ul>")
	if strings.Count(sidebar, `href="/p/regular-`) != 20 || strings.Contains(sidebar, workspace.Slug) ||
		!strings.Contains(sidebar, `href="/p/regular-20"`) || strings.Contains(sidebar, `href="/p/regular-21"`) {
		t.Error("sidebar did not list the first 20 regular projects")
	}

	for _, row := range strings.Split(body, `data-cy="project-row"`)[1:] {
		row, _, _ = strings.Cut(row, "</tr>")
		if strings.Contains(row, `data-name="My files"`) {
			if !strings.Contains(row, `data-role="Owner"`) || strings.Contains(row, `data-cy="btn-delete-project"`) {
				t.Error("admin's workspace row has an incorrect role or delete action")
			}
		} else if !strings.Contains(row, `data-role="Instance admin"`) || !strings.Contains(row, `data-cy="btn-delete-project"`) {
			t.Error("regular project row omitted the admin role or delete action")
		}
	}
	if strings.Count(body, `data-cy="project-row"`) != 22 || !strings.Contains(body, `data-name="My files"`) {
		t.Error("project list did not include the admin's workspace and all regular projects")
	}
}
