package e2e

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestHealthEndpoint(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	rr := env.Request("GET", "/health", nil, "")
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	if resp["status"] != "ok" {
		t.Errorf("Expected ok status, got %v", resp["status"])
	}
	if resp["version"] != "test" {
		t.Errorf("Expected build version in health response, got %v", resp["version"])
	}

	ready := env.Request("GET", "/health/ready", nil, "")
	env.AssertStatus(ready, http.StatusOK)
	readyResp := env.ParseResponse(ready)
	if readyResp["status"] != "ready" {
		t.Errorf("Expected ready status, got %v", readyResp["status"])
	}
	checks := readyResp["checks"].(map[string]interface{})
	if checks["database"] != "healthy" || checks["storage"] != "healthy" {
		t.Fatalf("Expected healthy readiness checks, got %v", checks)
	}
}

func TestAuth_LoginWithPassword(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)

	rr := env.Request("POST", "/api/v1/auth/login", map[string]string{
		"email":    user.Email,
		"password": "password123",
	}, "")

	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["access_token"] == nil {
		t.Error("Expected access_token in response")
	}
	if data["refresh_token"] == nil {
		t.Error("Expected refresh_token in response")
	}
}

func TestAuth_LoginWrongPassword(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	env.CreateUser("test@example.com", "Test User", false)

	rr := env.Request("POST", "/api/v1/auth/login", map[string]string{
		"email":    "test@example.com",
		"password": "wrongpassword",
	}, "")

	env.AssertStatus(rr, http.StatusUnauthorized)
}

func TestAuth_GetCurrentUser(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	token := env.GetToken(user)

	rr := env.Request("GET", "/api/v1/users/me", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["email"] != "test@example.com" {
		t.Errorf("Expected email test@example.com, got %v", data["email"])
	}
}

func TestAuth_UnauthorizedWithoutToken(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	rr := env.Request("GET", "/api/v1/users/me", nil, "")
	env.AssertStatus(rr, http.StatusUnauthorized)
}

func TestProjects_CreateAndList(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/projects", map[string]interface{}{
		"name": "Test Project",
		"slug": "test-project",
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["slug"] != "test-project" {
		t.Errorf("Expected slug test-project, got %v", data["slug"])
	}
	if data["storage_backend"] != "local" {
		t.Errorf("Expected global default backend local, got %v", data["storage_backend"])
	}

	rr = env.Request("GET", "/api/v1/projects", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp = env.ParseResponse(rr)
	paginatedData := resp["data"].(map[string]interface{})
	projects := paginatedData["data"].([]interface{})
	if len(projects) != 1 {
		t.Errorf("Expected 1 project, got %d", len(projects))
	}

	project := projects[0].(map[string]interface{})
	if project["owner_name"] != "Test User" {
		t.Errorf("Expected owner_name 'Test User', got %v", project["owner_name"])
	}
	if project["owner_email"] != "test@example.com" {
		t.Errorf("Expected owner_email 'test@example.com', got %v", project["owner_email"])
	}
}

func TestProjects_InstanceAdminListsProjectsWithoutMembership(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	env.CreateProject(owner, "Owner Project", "owner-project")

	admin := env.CreateUser("site-admin@test.com", "Site Admin", true)
	rr := env.Request(http.MethodGet, "/api/v1/projects", nil, env.GetToken(admin))
	env.AssertStatus(rr, http.StatusOK)

	page := env.ParseResponse(rr)["data"].(map[string]interface{})
	projects := page["data"].([]interface{})
	if len(projects) != 1 {
		t.Fatalf("instance administrator saw %d projects, want the one they can administer", len(projects))
	}
	if slug := projects[0].(map[string]interface{})["slug"]; slug != "owner-project" {
		t.Errorf("listed project slug = %v, want owner-project", slug)
	}
}

func TestProjects_GetBySlug(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rr := env.Request("GET", "/api/v1/projects/"+project.Slug, nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["name"] != "Test Project" {
		t.Errorf("Expected name 'Test Project', got %v", data["name"])
	}
}

func TestProjects_UpdateRequiresEditorRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	viewerToken := env.GetToken(viewer)

	rr := env.Request("PATCH", "/api/v1/projects/"+project.Slug, map[string]string{
		"name": "Updated Name",
	}, viewerToken)
	env.AssertStatus(rr, http.StatusForbidden)

	adminToken := env.GetToken(admin)
	rr = env.Request("PATCH", "/api/v1/projects/"+project.Slug, map[string]string{
		"name": "Updated Name",
	}, adminToken)
	env.AssertStatus(rr, http.StatusOK)
}

func TestProjects_DeleteRequiresAdminRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	editorToken := env.GetToken(editor)
	rr := env.Request("DELETE", "/api/v1/projects/"+project.Slug, nil, editorToken)
	env.AssertStatus(rr, http.StatusForbidden)

	adminToken := env.GetToken(admin)
	rr = env.Request("DELETE", "/api/v1/projects/"+project.Slug, nil, adminToken)
	env.AssertStatus(rr, http.StatusNoContent)
}

func TestMembers_CRUD(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	newUser := env.CreateUser("member@example.com", "Member", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	token := env.GetToken(admin)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/members", map[string]interface{}{
		"email": newUser.Email,
		"role":  "editor",
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/members", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	members := resp["data"].([]interface{})
	if len(members) != 2 {
		t.Errorf("Expected 2 members (admin + new), got %d", len(members))
	}

	rr = env.Request("PATCH", fmt.Sprintf("/api/v1/projects/%s/members/%s", project.Slug, newUser.ID), map[string]string{
		"role": "viewer",
	}, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/projects/%s/members/%s", project.Slug, newUser.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)
}

func TestMembers_NonAdminCannotManage(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	newUser := env.CreateUser("new@example.com", "New", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	editorToken := env.GetToken(editor)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/members", map[string]interface{}{
		"email": newUser.Email,
		"role":  "viewer",
	}, editorToken)
	env.AssertStatus(rr, http.StatusForbidden)
}

func TestFolders_CreateAndList(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
		"name":      "Documents",
		"parent_id": rootFolder.ID.String(),
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	folders := data["folders"].([]interface{})
	if len(folders) != 1 {
		t.Errorf("Expected 1 folder, got %d", len(folders))
	}
}

func TestFolders_NestedCreation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
		"name":      "Level1",
		"parent_id": rootFolder.ID.String(),
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	resp := env.ParseResponse(rr)
	level1 := resp["data"].(map[string]interface{})
	level1ID := level1["id"].(string)

	rr = env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
		"name":      "Level2",
		"parent_id": level1ID,
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	resp = env.ParseResponse(rr)
	level2 := resp["data"].(map[string]interface{})
	if level2["path"] != "/Level1/Level2" {
		t.Errorf("Expected path /Level1/Level2, got %v", level2["path"])
	}
}

func TestFolders_ViewerCannotCreate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	rootFolder := env.GetRootFolder(project)
	viewerToken := env.GetToken(viewer)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
		"name":      "Documents",
		"parent_id": rootFolder.ID.String(),
	}, viewerToken)
	env.AssertStatus(rr, http.StatusForbidden)
}

func TestFolders_RenameAndDelete(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, user, "OldName", &rootFolder.ID)

	rr := env.Request("PATCH", fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, folder.ID), map[string]string{
		"name": "NewName",
	}, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, folder.ID), nil, token)
	env.AssertStatus(rr, http.StatusNoContent)
}

func TestFiles_GetAndDownload(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)
	file := env.CreateFile(rootFolder, user, "test.txt", []byte("hello world"))

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["name"] != "test.txt" {
		t.Errorf("Expected name test.txt, got %v", data["name"])
	}

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s/download", project.Slug, file.ID), nil, token)
	if rr.Code != http.StatusOK && rr.Code != http.StatusTemporaryRedirect {
		t.Errorf("Expected 200 or 307, got %d", rr.Code)
	}
}

func TestFiles_ViewerCannotDelete(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	rootFolder := env.GetRootFolder(project)
	file := env.CreateFile(rootFolder, admin, "test.txt", []byte("content"))

	viewerToken := env.GetToken(viewer)

	rr := env.Request("DELETE", fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, viewerToken)
	env.AssertStatus(rr, http.StatusForbidden)
}

func TestFiles_EditorCanDelete(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	rootFolder := env.GetRootFolder(project)
	file := env.CreateFile(rootFolder, admin, "test.txt", []byte("content"))

	editorToken := env.GetToken(editor)

	rr := env.Request("DELETE", fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, editorToken)
	env.AssertStatus(rr, http.StatusNoContent)
}

func TestSearch(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)
	env.CreateFile(rootFolder, user, "document.pdf", []byte("content"))
	env.CreateFile(rootFolder, user, "image.png", []byte("content"))
	env.CreateFolder(project, user, "Documents", &rootFolder.ID)

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/search?q=doc", project.Slug), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	total := int(data["total"].(float64))
	if total < 1 {
		t.Errorf("Expected at least 1 search result, got %d", total)
	}
}

func TestGroups_AdminOnlyCRUD(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	regular := env.CreateUser("regular@example.com", "Regular", false)

	adminToken := env.GetToken(admin)
	regularToken := env.GetToken(regular)

	rr := env.Request("POST", "/api/v1/groups", map[string]string{
		"name": "Engineering",
	}, regularToken)
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request("POST", "/api/v1/groups", map[string]string{
		"name": "Engineering",
	}, adminToken)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("GET", "/api/v1/groups", nil, regularToken)
	env.AssertStatus(rr, http.StatusOK)
}

func TestShareGrants_CreateAndList(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	targetUser := env.CreateUser("target@example.com", "Target", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	token := env.GetToken(admin)

	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, admin, "Shared", &rootFolder.ID)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/shares", map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": targetUser.ID.String()},
		},
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/shares?resource_type=folder&resource_id=%s", project.Slug, folder.ID), nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	shares := resp["data"].([]interface{})
	if len(shares) != 1 {
		t.Errorf("Expected 1 share, got %d", len(shares))
	}
}

func TestShareGrants_ViewerCannotCreate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)
	targetUser := env.CreateUser("target@example.com", "Target", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, admin, "Shared", &rootFolder.ID)

	viewerToken := env.GetToken(viewer)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/shares", map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": targetUser.ID.String()},
		},
	}, viewerToken)
	env.AssertStatus(rr, http.StatusForbidden)
}

func TestSharedWithMe(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", true)
	targetUser := env.CreateUser("target@example.com", "Target", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	adminToken := env.GetToken(admin)
	targetToken := env.GetToken(targetUser)

	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, admin, "SharedFolder", &rootFolder.ID)

	rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/shares", map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": targetUser.ID.String()},
		},
	}, adminToken)
	env.AssertStatus(rr, http.StatusCreated)

	rr = env.Request("GET", "/api/v1/shared", nil, targetToken)
	env.AssertStatus(rr, http.StatusOK)
}

func TestAuditLogs_AdminOnly(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	adminToken := env.GetToken(admin)
	editorToken := env.GetToken(editor)

	rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/audit", nil, editorToken)
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/audit", nil, adminToken)
	env.AssertStatus(rr, http.StatusOK)
}

func TestFolderTree(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)
	docs := env.CreateFolder(project, user, "Documents", &rootFolder.ID)
	env.CreateFolder(project, user, "Reports", &docs.ID)
	env.CreateFolder(project, user, "Images", &rootFolder.ID)

	rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders/tree", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	tree := resp["data"].([]interface{})
	if len(tree) != 2 {
		t.Errorf("Expected 2 top-level folders, got %d", len(tree))
	}
}

func TestPersonalAccessTokens(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/tokens", map[string]string{
		"name": "CI Token",
	}, token)
	env.AssertStatus(rr, http.StatusCreated)

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	patToken := data["token"].(string)
	pat := data["pat"].(map[string]interface{})
	patID := pat["id"].(string)

	if patToken == "" {
		t.Error("Expected PAT token in response")
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, patToken)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request("GET", "/api/v1/tokens", nil, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request("DELETE", "/api/v1/tokens/"+patID, nil, token)
	env.AssertStatus(rr, http.StatusNoContent)
}

func TestNonMemberCannotAccessProject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@example.com", "Owner", false)
	outsider := env.CreateUser("outsider@example.com", "Outsider", false)
	project := env.CreateProject(owner, "Private Project", "private-project")

	outsiderToken := env.GetToken(outsider)

	rr := env.Request("GET", "/api/v1/projects/"+project.Slug, nil, outsiderToken)
	env.AssertStatus(rr, http.StatusForbidden)

	rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders", nil, outsiderToken)
	env.AssertStatus(rr, http.StatusForbidden)
}

func TestRoleBasedPermissions(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@example.com", "Admin", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)

	project := env.CreateProject(admin, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)
	env.AddMember(project.ID, viewer.ID, model.RoleViewer)

	rootFolder := env.GetRootFolder(project)

	viewerToken := env.GetToken(viewer)
	editorToken := env.GetToken(editor)
	adminToken := env.GetToken(admin)

	t.Run("view project - viewer", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug, nil, viewerToken)
		env.AssertStatus(rr, http.StatusOK)
	})
	t.Run("view project - editor", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug, nil, editorToken)
		env.AssertStatus(rr, http.StatusOK)
	})
	t.Run("view project - admin", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug, nil, adminToken)
		env.AssertStatus(rr, http.StatusOK)
	})

	t.Run("list folders - all roles can view", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders", nil, viewerToken)
		env.AssertStatus(rr, http.StatusOK)
		rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders", nil, editorToken)
		env.AssertStatus(rr, http.StatusOK)
		rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/folders", nil, adminToken)
		env.AssertStatus(rr, http.StatusOK)
	})

	t.Run("create folder - viewer forbidden", func(t *testing.T) {
		rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
			"name":      "ViewerFolder",
			"parent_id": rootFolder.ID.String(),
		}, viewerToken)
		env.AssertStatus(rr, http.StatusForbidden)
	})

	t.Run("create folder - editor allowed", func(t *testing.T) {
		rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
			"name":      "EditorFolder",
			"parent_id": rootFolder.ID.String(),
		}, editorToken)
		env.AssertStatus(rr, http.StatusCreated)
	})

	t.Run("create folder - admin allowed", func(t *testing.T) {
		rr := env.Request("POST", "/api/v1/projects/"+project.Slug+"/folders", map[string]interface{}{
			"name":      "AdminFolder",
			"parent_id": rootFolder.ID.String(),
		}, adminToken)
		env.AssertStatus(rr, http.StatusCreated)
	})

	t.Run("view audit logs - viewer forbidden", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/audit", nil, viewerToken)
		env.AssertStatus(rr, http.StatusForbidden)
	})

	t.Run("view audit logs - editor forbidden", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/audit", nil, editorToken)
		env.AssertStatus(rr, http.StatusForbidden)
	})

	t.Run("view audit logs - admin allowed", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/audit", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Logf("Audit logs response: %d - %s", rr.Code, rr.Body.String())
		}
		if rr.Code == http.StatusForbidden {
			t.Error("Admin should have access to audit logs")
		}
	})

	t.Run("view members - all roles can view", func(t *testing.T) {
		rr := env.Request("GET", "/api/v1/projects/"+project.Slug+"/members", nil, viewerToken)
		env.AssertStatus(rr, http.StatusOK)
		rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/members", nil, editorToken)
		env.AssertStatus(rr, http.StatusOK)
		rr = env.Request("GET", "/api/v1/projects/"+project.Slug+"/members", nil, adminToken)
		env.AssertStatus(rr, http.StatusOK)
	})
}
