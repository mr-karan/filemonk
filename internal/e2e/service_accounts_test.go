package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestServiceAccounts_AdminCanCreate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name":  "CI Bot",
		"email": "ci@service.local",
	}, adminToken)

	if rr.Code != http.StatusCreated {
		t.Errorf("Expected 201, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	if data["name"] != "CI Bot" {
		t.Errorf("Expected name 'CI Bot', got %v", data["name"])
	}
	if data["is_service_account"] != true {
		t.Error("Service account flag should be true")
	}
}

func TestServiceAccounts_NonAdminCannotCreate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	userToken := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name": "CI Bot",
	}, userToken)

	if rr.Code != http.StatusForbidden {
		t.Errorf("Expected 403, got %d", rr.Code)
	}
}

func TestServiceAccounts_CreateToken(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name": "CI Bot",
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Failed to create service account: %d", rr.Code)
	}

	resp := env.ParseResponse(rr)
	saData := resp["data"].(map[string]interface{})
	saID := saData["id"].(string)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/service-accounts/%s/tokens", saID), map[string]string{
		"name": "Deploy Token",
	}, adminToken)

	if rr.Code != http.StatusCreated {
		t.Errorf("Expected 201, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	resp = env.ParseResponse(rr)
	tokenData := resp["data"].(map[string]interface{})
	saToken := tokenData["token"].(string)

	if saToken == "" {
		t.Error("Expected token in response")
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, saToken)
	if rr.Code != http.StatusOK {
		t.Errorf("Service account token should authenticate: %d", rr.Code)
	}

	resp = env.ParseResponse(rr)
	meData := resp["data"].(map[string]interface{})
	if meData["id"] != saID {
		t.Error("Service account token should return the service account user")
	}
}

func TestServiceAccounts_CanAccessProjects(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	project := env.CreateProject(admin, "API Project", "api-project")
	rootFolder := env.GetRootFolder(project)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name": "API Bot",
	}, adminToken)
	resp := env.ParseResponse(rr)
	saData := resp["data"].(map[string]interface{})
	saID := saData["id"].(string)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/service-accounts/%s/tokens", saID), map[string]any{
		"name":      "API Token",
		"read_only": false,
	}, adminToken)
	resp = env.ParseResponse(rr)
	tokenData := resp["data"].(map[string]interface{})
	saToken := tokenData["token"].(string)

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s", project.Slug), nil, saToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("SA without membership should be forbidden: %d", rr.Code)
	}

	saEmail := saData["email"].(string)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/members", project.Slug), map[string]interface{}{
		"email": saEmail,
		"role":  "editor",
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Failed to add SA as member: %d - %s", rr.Code, rr.Body.String())
	}

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s", project.Slug), nil, saToken)
	if rr.Code != http.StatusOK {
		t.Errorf("SA with membership should access project: %d", rr.Code)
	}

	rr = uploadFile(env, project.Slug, rootFolder.ID.String(), "api-uploaded.txt", []byte("API content"), saToken)
	if rr.Code != http.StatusNoContent {
		t.Errorf("SA editor should upload: %d - %s", rr.Code, rr.Body.String())
	}
}

func TestServiceAccounts_TokenRevocation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name": "Temp Bot",
	}, adminToken)
	resp := env.ParseResponse(rr)
	saData := resp["data"].(map[string]interface{})
	saID := saData["id"].(string)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/service-accounts/%s/tokens", saID), map[string]string{
		"name": "Temp Token",
	}, adminToken)
	resp = env.ParseResponse(rr)
	tokenData := resp["data"].(map[string]interface{})
	saToken := tokenData["token"].(string)

	rr = env.Request("GET", "/api/v1/users/me", nil, saToken)
	if rr.Code != http.StatusOK {
		t.Error("Token should work before deletion")
	}

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/service-accounts/%s", saID), nil, adminToken)
	if rr.Code != http.StatusNoContent {
		t.Errorf("Delete should succeed: %d", rr.Code)
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, saToken)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("Token of deleted SA should fail: %d", rr.Code)
	}
}

func TestServiceAccounts_Delete(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	rr := env.Request("POST", "/api/v1/service-accounts", map[string]string{
		"name": "Delete Me",
	}, adminToken)
	resp := env.ParseResponse(rr)
	saData := resp["data"].(map[string]interface{})
	saID := saData["id"].(string)

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/service-accounts/%s", saID), nil, adminToken)
	if rr.Code != http.StatusNoContent {
		t.Errorf("Delete should succeed: %d", rr.Code)
	}

	rr = env.Request("GET", fmt.Sprintf("/api/v1/service-accounts/%s", saID), nil, adminToken)
	if rr.Code != http.StatusNotFound {
		t.Errorf("Deleted SA should return 404: %d", rr.Code)
	}
}

func TestServiceAccounts_List(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	adminToken := env.GetToken(admin)

	want := map[string]string{}
	for _, name := range []string{"Deploy Bot", "Backup Bot"} {
		rr := env.Request(http.MethodPost, "/api/v1/service-accounts", map[string]string{"name": name}, adminToken)
		env.AssertStatus(rr, http.StatusCreated)
		account := env.ParseResponse(rr)["data"].(map[string]any)
		want[account["id"].(string)] = name
	}

	rr := env.Request(http.MethodGet, "/api/v1/service-accounts", nil, adminToken)
	env.AssertStatus(rr, http.StatusOK)

	resp := env.ParseResponse(rr)
	paginatedData := resp["data"].(map[string]interface{})
	accounts := paginatedData["data"].([]interface{})
	for _, value := range accounts {
		account := value.(map[string]any)
		id, _ := account["id"].(string)
		name, ok := want[id]
		if !ok || account["name"] != name || account["is_service_account"] != true {
			t.Fatalf("unexpected service account in list: %v", account)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Errorf("service account list omitted %v", want)
	}
}

func TestPAT_UserCanCreateOwn(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/tokens", map[string]string{
		"name": "My API Token",
	}, token)

	if rr.Code != http.StatusCreated {
		t.Errorf("Expected 201, got %d", rr.Code)
	}

	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	patToken := data["token"].(string)

	if patToken == "" {
		t.Error("Expected PAT token in response")
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, patToken)
	if rr.Code != http.StatusOK {
		t.Errorf("PAT should authenticate: %d", rr.Code)
	}
}

func TestPAT_CanAccessProjectsLikeUser(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	token := env.GetToken(user)
	project := env.CreateProject(user, "PAT Test", "pat-test")
	rootFolder := env.GetRootFolder(project)

	rr := env.Request("POST", "/api/v1/tokens", map[string]any{
		"name":      "Project Token",
		"read_only": false,
	}, token)
	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	patToken := data["token"].(string)

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s", project.Slug), nil, patToken)
	if rr.Code != http.StatusOK {
		t.Errorf("PAT should access user's projects: %d", rr.Code)
	}

	rr = uploadFile(env, project.Slug, rootFolder.ID.String(), "pat-file.txt", []byte("PAT content"), patToken)
	if rr.Code != http.StatusNoContent {
		t.Errorf("PAT should upload to user's projects: %d", rr.Code)
	}
}

func TestPAT_ListAndRevoke(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/tokens", map[string]string{
		"name": "Token 1",
	}, token)
	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	patData := data["pat"].(map[string]interface{})
	patID := patData["id"].(string)
	patToken := data["token"].(string)

	rr = env.Request("GET", "/api/v1/tokens", nil, token)
	env.AssertStatus(rr, http.StatusOK)
	var listed struct {
		Data struct {
			Data []model.PersonalAccessToken
		}
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode token list: %v", err)
	}
	if len(listed.Data.Data) != 1 || listed.Data.Data[0].ID.String() != patID || listed.Data.Data[0].Name != "Token 1" {
		t.Fatalf("token list did not contain the created token %s: %s", patID, rr.Body.String())
	}

	env.AssertStatus(env.Request(http.MethodGet, "/api/v1/users/me", nil, patToken), http.StatusOK)
	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/tokens/%s", patID), nil, token)
	if rr.Code != http.StatusNoContent {
		t.Errorf("Revoke should succeed: %d", rr.Code)
	}

	rr = env.Request("GET", "/api/v1/users/me", nil, patToken)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("Revoked PAT should fail: %d", rr.Code)
	}
}

func TestPAT_CannotManageOtherUserTokens(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user1 := env.CreateUser("user1@test.com", "User 1", false)
	user2 := env.CreateUser("user2@test.com", "User 2", false)
	token1 := env.GetToken(user1)
	token2 := env.GetToken(user2)

	rr := env.Request("POST", "/api/v1/tokens", map[string]string{
		"name": "User1 Token",
	}, token1)
	resp := env.ParseResponse(rr)
	data := resp["data"].(map[string]interface{})
	patData := data["pat"].(map[string]interface{})
	patID := patData["id"].(string)

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/tokens/%s", patID), nil, token2)
	if rr.Code != http.StatusNotFound {
		t.Errorf("Should not be able to delete other user's token: %d", rr.Code)
	}
}

func TestAdminJobs_ListJobs(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	user := env.CreateUser("user@test.com", "User", false)

	adminToken := env.GetToken(admin)
	userToken := env.GetToken(user)

	rr := env.Request("GET", "/api/v1/admin/jobs", nil, userToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Non-admin should be forbidden: %d", rr.Code)
	}

	rr = env.Request("GET", "/api/v1/admin/jobs", nil, adminToken)
	if rr.Code != http.StatusOK {
		t.Errorf("Admin should list jobs: %d - %s", rr.Code, rr.Body.String())
	}
}

func TestSharing_GroupShare(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	member1 := env.CreateUser("member1@test.com", "Member 1", false)
	member2 := env.CreateUser("member2@test.com", "Member 2", false)

	adminToken := env.GetToken(admin)
	member1Token := env.GetToken(member1)
	member2Token := env.GetToken(member2)

	rr := env.Request("POST", "/api/v1/groups", map[string]string{
		"name": "Engineering",
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Failed to create group: %d", rr.Code)
	}
	resp := env.ParseResponse(rr)
	groupData := resp["data"].(map[string]interface{})
	groupID := groupData["id"].(string)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/groups/%s/members", groupID), map[string]string{
		"user_id": member1.ID.String(),
	}, adminToken)
	env.AssertStatus(rr, http.StatusNoContent)
	rr = env.Request("POST", fmt.Sprintf("/api/v1/groups/%s/members", groupID), map[string]string{
		"user_id": member2.ID.String(),
	}, adminToken)
	env.AssertStatus(rr, http.StatusNoContent)

	project := env.CreateProject(admin, "Shared Project", "shared-project")
	rootFolder := env.GetRootFolder(project)
	sharedFolder := env.CreateFolder(project, admin, "Team Docs", &rootFolder.ID)

	rr = env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/shares", project.Slug), map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   sharedFolder.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "group", "id": groupID},
		},
	}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Failed to create share: %d - %s", rr.Code, rr.Body.String())
	}

	for _, token := range []string{member1Token, member2Token} {
		list := listShares(t, env, token)
		if len(list.Folders) != 1 || list.Folders[0].Folder.ID != sharedFolder.ID || list.Folders[0].Role != model.RoleViewer {
			t.Errorf("group member did not see folder %s with viewer access", sharedFolder.ID)
		}
	}
}

func TestSharing_FileShareToUser(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	recipient := env.CreateUser("recipient@test.com", "Recipient", false)

	ownerToken := env.GetToken(owner)
	recipientToken := env.GetToken(recipient)

	project := env.CreateProject(owner, "File Share Test", "file-share-test")
	rootFolder := env.GetRootFolder(project)
	file := env.CreateFile(rootFolder, owner, "secret.pdf", []byte("Confidential"))

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, file.ID), nil, recipientToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Recipient should not access file before share: %d", rr.Code)
	}

	rr = env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/shares", project.Slug), map[string]interface{}{
		"resource_type": "file",
		"resource_id":   file.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": recipient.ID.String()},
		},
	}, ownerToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Share creation failed: %d", rr.Code)
	}

	list := listShares(t, env, recipientToken)
	if len(list.Files) != 1 || list.Files[0].File.ID != file.ID || list.Files[0].Role != model.RoleViewer {
		t.Errorf("recipient did not see file %s with viewer access", file.ID)
	}
}

func TestSharing_ShareWithEditorRole(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	collaborator := env.CreateUser("collaborator@test.com", "Collaborator", false)

	ownerToken := env.GetToken(owner)
	collaboratorToken := env.GetToken(collaborator)

	project := env.CreateProject(owner, "Collab Project", "collab-project")
	rootFolder := env.GetRootFolder(project)
	sharedFolder := env.CreateFolder(project, owner, "Shared", &rootFolder.ID)

	rr := env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/shares", project.Slug), map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   sharedFolder.ID.String(),
		"role":          "editor",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": collaborator.ID.String()},
		},
	}, ownerToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Share creation failed: %d", rr.Code)
	}

	path := fmt.Sprintf("/api/v1/shared/folders/%s/folders", sharedFolder.ID)
	rr = env.Request(http.MethodPost, path, map[string]string{"name": "Drafts"}, collaboratorToken)
	env.AssertStatus(rr, http.StatusCreated)
	folder := env.ParseResponse(rr)["data"].(map[string]any)
	if folder["parent_id"] != sharedFolder.ID.String() || folder["name"] != "Drafts" {
		t.Errorf("editor did not create Drafts under the shared folder: %s", rr.Body.String())
	}
}

func TestSharing_DeleteShare(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	recipient := env.CreateUser("recipient@test.com", "Recipient", false)

	ownerToken := env.GetToken(owner)
	recipientToken := env.GetToken(recipient)

	project := env.CreateProject(owner, "Delete Share Test", "delete-share-test")
	rootFolder := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Temp Share", &rootFolder.ID)

	rr := env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/shares", project.Slug), map[string]interface{}{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "viewer",
		"subjects": []map[string]interface{}{
			{"type": "user", "id": recipient.ID.String()},
		},
	}, ownerToken)
	resp := env.ParseResponse(rr)
	sharesData := resp["data"].([]interface{})
	shareData := sharesData[0].(map[string]interface{})
	shareID := shareData["id"].(string)

	folderPath := "/api/v1/shared/folders/" + folder.ID.String()
	env.AssertStatus(env.Request(http.MethodGet, folderPath, nil, recipientToken), http.StatusOK)

	rr = env.Request("DELETE", fmt.Sprintf("/api/v1/projects/%s/shares/%s", project.Slug, shareID), nil, ownerToken)
	if rr.Code != http.StatusNoContent {
		t.Errorf("Delete share should succeed: %d", rr.Code)
	}

	env.AssertStatus(env.Request(http.MethodGet, folderPath, nil, recipientToken), http.StatusNotFound)
	if shares := listShares(t, env, recipientToken); len(shares.Folders) != 0 || shares.FolderTotal != 0 {
		t.Fatalf("revoked folder remains in the recipient's share list: %+v", shares)
	}
}

func listShares(t *testing.T, env *testutil.TestEnv, token string) handler.SharedListResponse {
	t.Helper()
	rr := env.Request(http.MethodGet, "/api/v1/shared", nil, token)
	env.AssertStatus(rr, http.StatusOK)
	var response struct {
		Data handler.SharedListResponse
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode shared list: %v", err)
	}
	return response.Data
}

func TestAdminUser_CanManageAllUsers(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	admin := env.CreateUser("admin@test.com", "Admin", true)
	user := env.CreateUser("user@test.com", "User", false)

	adminToken := env.GetToken(admin)
	userToken := env.GetToken(user)

	rr := env.Request("GET", "/api/v1/users", nil, adminToken)
	if rr.Code != http.StatusOK {
		t.Errorf("Admin should list users: %d", rr.Code)
	}

	rr = env.Request("GET", "/api/v1/users", nil, userToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Non-admin should be forbidden: %d", rr.Code)
	}

	rr = env.Request("PATCH", fmt.Sprintf("/api/v1/users/%s", user.ID), map[string]interface{}{
		"name": "Updated User",
	}, adminToken)
	if rr.Code != http.StatusOK {
		t.Errorf("Admin should update users: %d", rr.Code)
	}

	rr = env.Request("PATCH", fmt.Sprintf("/api/v1/users/%s", admin.ID), map[string]interface{}{
		"name": "Hacker",
	}, userToken)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Non-admin should not update users: %d", rr.Code)
	}
}

func TestEdgeCases_EmptyProjectName(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/projects", map[string]interface{}{
		"name":            "",
		"slug":            "empty-name",
		"storage_backend": "local",
	}, token)

	env.AssertStatus(rr, http.StatusBadRequest)
}

func TestEdgeCases_DuplicateSlug(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	token := env.GetToken(user)

	env.CreateProject(user, "First Project", "duplicate-slug")

	rr := env.Request("POST", "/api/v1/projects", map[string]interface{}{
		"name":            "Second Project",
		"slug":            "duplicate-slug",
		"storage_backend": "local",
	}, token)

	if rr.Code != http.StatusConflict {
		t.Errorf("Expected 409 Conflict for duplicate slug, got %d", rr.Code)
	}
}

func TestEdgeCases_InvalidUUID(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/not-a-uuid", project.Slug), nil, token)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("Expected 400 for invalid UUID, got %d", rr.Code)
	}
}

func TestEdgeCases_NonExistentResource(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	project := env.CreateProject(user, "Test Project", "test-project")
	token := env.GetToken(user)

	fakeUUID := "00000000-0000-0000-0000-000000000000"

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, fakeUUID), nil, token)
	if rr.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", rr.Code)
	}

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, fakeUUID), nil, token)
	if rr.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", rr.Code)
	}
}

func TestEdgeCases_CrossProjectAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user1 := env.CreateUser("user1@test.com", "User 1", false)
	user2 := env.CreateUser("user2@test.com", "User 2", false)

	project1 := env.CreateProject(user1, "Project 1", "project-1")
	project2 := env.CreateProject(user2, "Project 2", "project-2")
	rootFolder1 := env.GetRootFolder(project1)
	file1 := env.CreateFile(rootFolder1, user1, "private.txt", []byte("Private"))

	token2 := env.GetToken(user2)

	rr := env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", project1.Slug, file1.ID), nil, token2)
	if rr.Code != http.StatusForbidden {
		t.Errorf("Should not access other project's file: %d", rr.Code)
	}

	rr = env.Request("GET", fmt.Sprintf("/api/v1/projects/%s/files/%s", project2.Slug, file1.ID), nil, token2)
	if rr.Code != http.StatusNotFound {
		t.Errorf("File from project1 should not exist in project2 context: %d", rr.Code)
	}
}

func TestRoles_OwnerHasAdminAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	user := env.CreateUser("user@test.com", "User", false)
	otherUser := env.CreateUser("other@test.com", "Other", false)
	token := env.GetToken(user)

	rr := env.Request("POST", "/api/v1/projects", map[string]interface{}{
		"name":            "My Project",
		"slug":            "my-project",
		"storage_backend": "local",
	}, token)
	if rr.Code != http.StatusCreated {
		t.Fatalf("Project creation failed: %d", rr.Code)
	}

	rr = env.Request("GET", "/api/v1/projects/my-project", nil, token)
	if rr.Code != http.StatusOK {
		t.Errorf("Owner should access own project: %d", rr.Code)
	}

	rr = env.Request("PATCH", "/api/v1/projects/my-project", map[string]interface{}{
		"name": "Renamed Project",
	}, token)
	if rr.Code != http.StatusOK {
		t.Errorf("Owner should update own project (admin privilege): %d", rr.Code)
	}

	rr = env.Request("POST", "/api/v1/projects/my-project/members", map[string]interface{}{
		"email": otherUser.Email,
		"role":  "viewer",
	}, token)
	if rr.Code != http.StatusCreated {
		t.Errorf("Owner should manage members (admin privilege): %d - %s", rr.Code, rr.Body.String())
	}
}

func TestProjectMember_CannotAddMemberToOthersProject(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("owner@test.com", "Owner", false)
	editor := env.CreateUser("editor@test.com", "Editor", false)
	outsider := env.CreateUser("outsider@test.com", "Outsider", false)

	project := env.CreateProject(owner, "Test Project", "test-project")
	env.AddMember(project.ID, editor.ID, model.RoleEditor)

	editorToken := env.GetToken(editor)

	rr := env.Request("POST", fmt.Sprintf("/api/v1/projects/%s/members", project.Slug), map[string]interface{}{
		"email": outsider.Email,
		"role":  "viewer",
	}, editorToken)

	if rr.Code != http.StatusForbidden {
		t.Errorf("Editor should not be able to add members: %d", rr.Code)
	}
}
