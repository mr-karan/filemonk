package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestCustomRolePermissionsAndAssignment(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("custom-owner@test.com", "Owner", false)
	instanceAdmin := env.CreateUser("custom-admin@test.com", "Instance Admin", true)
	reader := env.CreateUser("custom-reader@test.com", "Reader", false)
	manager := env.CreateUser("custom-manager@test.com", "Manager", false)
	metadataEditor := env.CreateUser("custom-metadata@test.com", "Metadata editor", false)
	spare := env.CreateUser("custom-spare@test.com", "Spare", false)
	project := env.CreateProject(owner, "Custom roles", "custom-roles")
	root := env.GetRootFolder(project)
	file := env.CreateFile(root, owner, "policy.txt", []byte("policy"))

	adminToken := env.GetToken(instanceAdmin)
	ownerToken := env.GetToken(owner)

	readerRole := createRole(t, env, adminToken, map[string]any{
		"slug":         "reader_without_download",
		"scope":        "project",
		"display_name": "Reader without download",
		"permissions":  []string{"project.read", "folder.read", "file.read"},
	})

	rr := env.Request(http.MethodPost, "/api/v1/projects/custom-roles/members", map[string]any{
		"email": reader.Email, "role_id": readerRole.ID,
	}, ownerToken)
	env.AssertStatus(rr, http.StatusCreated)
	var assignment struct {
		Data model.ProjectMemberWithUser `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &assignment); err != nil {
		t.Fatal(err)
	}
	if assignment.Data.Role != model.RoleViewer || assignment.Data.RoleID != readerRole.ID {
		t.Fatalf("unexpected custom role assignment response: %s", rr.Body.String())
	}

	readerToken := env.GetToken(reader)
	filePath := "/api/v1/projects/custom-roles/files/" + file.ID.String()
	env.AssertStatus(env.Request(http.MethodGet, filePath, nil, readerToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, filePath+"/download", nil, readerToken), http.StatusForbidden)

	rr = env.Request(http.MethodPatch, "/api/v1/admin/roles/"+readerRole.ID.String(), map[string]any{
		"slug":         readerRole.Slug,
		"scope":        readerRole.Scope,
		"display_name": readerRole.DisplayName,
		"permissions":  []string{"project.read", "folder.read", "file.read", "file.download"},
	}, adminToken)
	env.AssertStatus(rr, http.StatusOK)
	env.AssertStatus(env.Request(http.MethodGet, filePath+"/download", nil, readerToken), http.StatusOK)

	metadataRole := createRole(t, env, adminToken, map[string]any{
		"slug":         "metadata_editor",
		"scope":        "project",
		"display_name": "Metadata editor",
		"permissions":  []string{"project.read", "folder.read", "file.read", "file.metadata.edit"},
	})
	rr = env.Request(http.MethodPost, "/api/v1/projects/custom-roles/members", map[string]any{
		"email": metadataEditor.Email, "role_id": metadataRole.ID,
	}, ownerToken)
	env.AssertStatus(rr, http.StatusCreated)
	metadataToken := env.GetToken(metadataEditor)
	expiresAt := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	env.AssertStatus(env.Request(http.MethodPatch, filePath+"/metadata", map[string]any{
		"expires_at": expiresAt,
	}, metadataToken), http.StatusOK)
	env.AssertStatus(env.Request(http.MethodPatch, filePath+"/name", map[string]any{
		"name": "renamed.txt",
	}, metadataToken), http.StatusForbidden)
	// The compatibility endpoint requires every file-update permission, so it
	// cannot be used to bypass the field-specific routes.
	env.AssertStatus(env.Request(http.MethodPatch, filePath, map[string]any{
		"expires_at": expiresAt,
	}, metadataToken), http.StatusForbidden)

	managerRole := createRole(t, env, adminToken, map[string]any{
		"slug":         "member_manager",
		"scope":        "project",
		"display_name": "Member manager",
		"permissions":  []string{"project.read", "member.read", "member.manage"},
	})
	rr = env.Request(http.MethodPost, "/api/v1/projects/custom-roles/members", map[string]any{
		"email": manager.Email, "role_id": managerRole.ID,
	}, ownerToken)
	env.AssertStatus(rr, http.StatusCreated)

	destructiveRole := createRole(t, env, adminToken, map[string]any{
		"slug":         "project_destroyer",
		"scope":        "project",
		"display_name": "Project destroyer",
		"permissions":  []string{"project.read", "project.delete"},
	})
	rr = env.Request(http.MethodPost, "/api/v1/projects/custom-roles/members", map[string]any{
		"email": spare.Email, "role_id": destructiveRole.ID,
	}, env.GetToken(manager))
	env.AssertStatus(rr, http.StatusForbidden)

	// Assigned roles cannot be deleted out from under their bindings.
	rr = env.Request(http.MethodDelete, "/api/v1/admin/roles/"+readerRole.ID.String(), nil, adminToken)
	env.AssertStatus(rr, http.StatusConflict)

	viewer, err := env.AuthorizationRepo.GetRoleByScopeAndSlug(t.Context(), "project", "viewer")
	if err != nil || viewer == nil {
		t.Fatalf("load built-in viewer: role=%v err=%v", viewer, err)
	}
	rr = env.Request(http.MethodPatch, "/api/v1/admin/roles/"+viewer.ID.String(), map[string]any{
		"slug": "viewer", "scope": "project", "display_name": "Changed", "permissions": []string{"project.read"},
	}, adminToken)
	env.AssertStatus(rr, http.StatusBadRequest)
}

func createRole(t *testing.T, env *testutil.TestEnv, token string, body map[string]any) repository.RoleDefinition {
	t.Helper()
	rr := env.Request(http.MethodPost, "/api/v1/admin/roles", body, token)
	env.AssertStatus(rr, http.StatusCreated)

	var response struct {
		Data repository.RoleDefinition `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode role response: %v", err)
	}
	if response.Data.ID.String() == "00000000-0000-0000-0000-000000000000" {
		t.Fatal("created role has no ID")
	}
	return response.Data
}
