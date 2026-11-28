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

	rr := login(env, user.Email, "password123")
	env.AssertStatus(rr, http.StatusOK)

	data := env.ParseResponse(rr)["data"].(map[string]interface{})
	access, _ := data["access_token"].(string)
	refresh, _ := data["refresh_token"].(string)
	if access == "" || refresh == "" {
		t.Fatal("login did not issue an access and refresh token")
	}

	rr = env.Request(http.MethodGet, "/api/v1/users/me", nil, access)
	env.AssertStatus(rr, http.StatusOK)
	if got := env.ParseResponse(rr)["data"].(map[string]interface{})["email"]; got != user.Email {
		t.Errorf("authenticated email = %v, want %q", got, user.Email)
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
		t.Fatalf("expected one project, got %d", len(projects))
	}

	project := projects[0].(map[string]interface{})
	if project["slug"] != "test-project" {
		t.Errorf("listed project slug = %v, want test-project", project["slug"])
	}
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

func TestProjects_EditorCanUpdateName(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@example.com", "Owner", false)
	editor := env.CreateUser("editor@example.com", "Editor", false)
	project := env.CreateProject(owner, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	path := "/api/v1/projects/" + project.Slug
	token := env.GetToken(editor)
	rr := env.Request(http.MethodPatch, path, map[string]string{"name": "Updated Name"}, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request(http.MethodGet, path, nil, token)
	env.AssertStatus(rr, http.StatusOK)
	if got := env.ParseResponse(rr)["data"].(map[string]interface{})["name"]; got != "Updated Name" {
		t.Errorf("project name after update = %q, want Updated Name", got)
	}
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
	if len(folders) != 1 || folders[0].(map[string]interface{})["name"] != "Documents" {
		t.Errorf("listed folders = %v, want only Documents", folders)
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

func TestFolders_RenamePersists(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("test@example.com", "Test User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, user, "OldName", &rootFolder.ID)

	path := fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, folder.ID)
	rr := env.Request(http.MethodPatch, path, map[string]string{"name": "NewName"}, token)
	env.AssertStatus(rr, http.StatusOK)

	rr = env.Request(http.MethodGet, path, nil, token)
	env.AssertStatus(rr, http.StatusOK)
	if got := env.ParseResponse(rr)["data"].(map[string]interface{})["path"]; got != "/NewName" {
		t.Errorf("folder path after rename = %q, want /NewName", got)
	}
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
	env.AssertStatus(rr, http.StatusOK)
	if got := rr.Body.String(); got != "hello world" {
		t.Errorf("download body = %q, want hello world", got)
	}
}

func TestGroups_AdminCreatesAndRegularUserCanList(t *testing.T) {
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

	page := env.ParseResponse(rr)["data"].(map[string]interface{})
	groups := page["data"].([]interface{})
	if len(groups) != 1 || groups[0].(map[string]interface{})["name"] != "Engineering" {
		t.Errorf("listed groups = %v, want only Engineering", groups)
	}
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
		t.Fatalf("listed %d grants, want 1", len(shares))
	}

	grant := shares[0].(map[string]interface{})
	subject := grant["subject"].(map[string]interface{})
	user := subject["user"].(map[string]interface{})
	if grant["resource_id"] != folder.ID.String() || grant["role"] != "viewer" || user["id"] != targetUser.ID.String() {
		t.Errorf("listed grant = %v, want viewer access to folder %s for user %s", grant, folder.ID, targetUser.ID)
	}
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

	data := env.ParseResponse(rr)["data"].(map[string]interface{})
	folders := data["folders"].([]interface{})
	if len(folders) != 1 {
		t.Fatalf("listed %d shared folders, want 1", len(folders))
	}
	item := folders[0].(map[string]interface{})
	if item["role"] != "viewer" || item["folder"].(map[string]interface{})["id"] != folder.ID.String() {
		t.Errorf("shared folder = %v, want folder %s with viewer access", item, folder.ID)
	}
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
		t.Fatalf("expected two top-level folders, got %d", len(tree))
	}

	roots := make(map[string]map[string]interface{}, len(tree))
	for _, entry := range tree {
		folder := entry.(map[string]interface{})
		roots[folder["name"].(string)] = folder
	}
	if roots["Documents"] == nil || roots["Images"] == nil {
		t.Fatalf("expected Documents and Images at the root, got %v", tree)
	}
	children, _ := roots["Documents"]["children"].([]interface{})
	if len(children) != 1 || children[0].(map[string]interface{})["name"] != "Reports" {
		t.Errorf("Documents children = %v, want only Reports", children)
	}
	if children, _ := roots["Images"]["children"].([]interface{}); len(children) != 0 {
		t.Errorf("Images children = %v, want none", children)
	}
}
