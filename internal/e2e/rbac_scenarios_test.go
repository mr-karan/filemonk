package e2e

import (
	"fmt"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestRBACMatrix runs the complete RBAC permission matrix
func TestRBACMatrix(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	// Create test users for each role
	owner := env.CreateUser("owner@test.com", "Owner", true)
	adminUser := env.CreateUser("admin@test.com", "Admin User", false)
	editorUser := env.CreateUser("editor@test.com", "Editor User", false)
	viewerUser := env.CreateUser("viewer@test.com", "Viewer User", false)
	nonMember := env.CreateUser("nonmember@test.com", "Non Member", false)
	// A member who exists only to be the target of the role-update scenarios.
	// Pointing those at viewerUser promoted it to editor partway through the
	// test, so every later "viewer" assertion silently exercised an editor.
	spareUser := env.CreateUser("spare@test.com", "Spare Member", false)

	// Create project with owner
	project := env.CreateProject(owner, "RBAC Test Project", "rbac-test")

	// Add members with different roles
	env.AddMember(project.ID, adminUser.ID, model.RoleAdmin)
	env.AddMember(project.ID, editorUser.ID, model.RoleEditor)
	env.AddMember(project.ID, viewerUser.ID, model.RoleViewer)
	env.AddMember(project.ID, spareUser.ID, model.RoleViewer)

	// Create test resources
	rootFolder := env.GetRootFolder(project)
	testFolder := env.CreateFolder(project, owner, "test-folder", &rootFolder.ID)
	testFile := env.CreateFile(testFolder, owner, "test-file.txt", []byte("test content"))

	// Generate tokens
	tokens := map[string]string{
		"admin":           env.GetToken(adminUser),
		"editor":          env.GetToken(editorUser),
		"viewer":          env.GetToken(viewerUser),
		"non-member":      env.GetToken(nonMember),
		"unauthenticated": "",
	}

	// Store paths for reuse
	projectPath := fmt.Sprintf("/api/v1/projects/%s", project.Slug)
	foldersPath := fmt.Sprintf("/api/v1/projects/%s/folders", project.Slug)
	folderPath := fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, testFolder.ID)
	filePath := fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, testFile.ID)
	fileDownloadPath := fmt.Sprintf("/api/v1/projects/%s/files/%s/download", project.Slug, testFile.ID)
	fileActivityPath := fmt.Sprintf("/api/v1/projects/%s/files/%s/activity", project.Slug, testFile.ID)
	membersPath := fmt.Sprintf("/api/v1/projects/%s/members", project.Slug)
	memberPath := fmt.Sprintf("/api/v1/projects/%s/members/%s", project.Slug, spareUser.ID)
	auditPath := fmt.Sprintf("/api/v1/projects/%s/audit", project.Slug)
	sharesPath := fmt.Sprintf("/api/v1/projects/%s/shares?resource_type=file&resource_id=%s", project.Slug, testFile.ID)
	sharesPostPath := fmt.Sprintf("/api/v1/projects/%s/shares", project.Slug)

	t.Run("ProjectOperations", func(t *testing.T) {
		scenarios := []struct {
			desc       string
			role       string
			method     string
			path       string
			body       map[string]interface{}
			expectCode int
		}{
			// View project
			{"viewer can view project", "viewer", "GET", projectPath, nil, 200},
			{"editor can view project", "editor", "GET", projectPath, nil, 200},
			{"admin can view project", "admin", "GET", projectPath, nil, 200},
			{"non-member cannot view project", "non-member", "GET", projectPath, nil, 403},
			{"unauthenticated cannot view project", "unauthenticated", "GET", projectPath, nil, 401},

			// Update project
			{"viewer cannot update project", "viewer", "PATCH", projectPath, map[string]interface{}{"description": "updated"}, 403},
			{"editor can update project", "editor", "PATCH", projectPath, map[string]interface{}{"description": "updated"}, 200},
			{"editor cannot update storage quota", "editor", "PATCH", projectPath, map[string]interface{}{"storage_quota_bytes": 1024}, 403},
			{"admin can update project", "admin", "PATCH", projectPath, map[string]interface{}{"description": "updated"}, 200},
			// A project admin can no longer set the quota. A team's quota is
			// meant to bind the projects under it, and raising the project's
			// own override is a way out of it — as is moving the project to a
			// team with no quota. Both are now instance-admin only, which is
			// the same reasoning that made limits resolve most-restrictive.
			{"project admin cannot update storage quota", "admin", "PATCH", projectPath, map[string]interface{}{"storage_quota_bytes": 1024}, 403},
			{"project admin cannot reassign the owning team", "admin", "PATCH", projectPath, map[string]interface{}{"owner_group_id": "00000000-0000-0000-0000-000000000000"}, 403},
			{"non-member cannot update project", "non-member", "PATCH", projectPath, map[string]interface{}{"description": "updated"}, 403},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request(sc.method, sc.path, sc.body, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("FolderOperations", func(t *testing.T) {
		scenarios := []struct {
			desc       string
			role       string
			method     string
			path       string
			body       map[string]interface{}
			expectCode int
		}{
			// List folders
			{"viewer can list folders", "viewer", "GET", foldersPath, nil, 200},
			{"editor can list folders", "editor", "GET", foldersPath, nil, 200},
			{"admin can list folders", "admin", "GET", foldersPath, nil, 200},
			{"non-member cannot list folders", "non-member", "GET", foldersPath, nil, 403},

			// Create folder
			{"viewer cannot create folder", "viewer", "POST", foldersPath, map[string]interface{}{"name": "new-folder-v", "parent_id": rootFolder.ID.String()}, 403},
			{"editor can create folder", "editor", "POST", foldersPath, map[string]interface{}{"name": "new-folder-e", "parent_id": rootFolder.ID.String()}, 201},
			{"admin can create folder", "admin", "POST", foldersPath, map[string]interface{}{"name": "new-folder-a", "parent_id": rootFolder.ID.String()}, 201},
			{"non-member cannot create folder", "non-member", "POST", foldersPath, map[string]interface{}{"name": "new-folder-n", "parent_id": rootFolder.ID.String()}, 403},

			// Rename folder
			{"viewer cannot rename folder", "viewer", "PATCH", folderPath, map[string]interface{}{"name": "renamed-v"}, 403},
			{"editor can rename folder", "editor", "PATCH", folderPath, map[string]interface{}{"name": "renamed-e"}, 200},
			{"admin can rename folder", "admin", "PATCH", folderPath, map[string]interface{}{"name": "renamed-a"}, 200},
			{"non-member cannot rename folder", "non-member", "PATCH", folderPath, map[string]interface{}{"name": "renamed-n"}, 403},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request(sc.method, sc.path, sc.body, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("FileOperations", func(t *testing.T) {
		scenarios := []struct {
			desc       string
			role       string
			method     string
			path       string
			expectCode int
		}{
			// View file
			{"viewer can view file", "viewer", "GET", filePath, 200},
			{"editor can view file", "editor", "GET", filePath, 200},
			{"admin can view file", "admin", "GET", filePath, 200},
			{"non-member cannot view file", "non-member", "GET", filePath, 403},

			// Download file
			{"viewer can download file", "viewer", "GET", fileDownloadPath, 200},
			{"editor can download file", "editor", "GET", fileDownloadPath, 200},
			{"admin can download file", "admin", "GET", fileDownloadPath, 200},
			{"non-member cannot download file", "non-member", "GET", fileDownloadPath, 403},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request(sc.method, sc.path, nil, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("MemberOperations", func(t *testing.T) {
		scenarios := []struct {
			desc       string
			role       string
			method     string
			path       string
			body       map[string]interface{}
			expectCode int
		}{
			// List members
			{"viewer can list members", "viewer", "GET", membersPath, nil, 200},
			{"editor can list members", "editor", "GET", membersPath, nil, 200},
			{"admin can list members", "admin", "GET", membersPath, nil, 200},
			{"non-member cannot list members", "non-member", "GET", membersPath, nil, 403},

			// Update member
			{"viewer cannot update member", "viewer", "PATCH", memberPath, map[string]interface{}{"role": "editor"}, 403},
			{"editor cannot update member", "editor", "PATCH", memberPath, map[string]interface{}{"role": "editor"}, 403},
			{"admin can update member", "admin", "PATCH", memberPath, map[string]interface{}{"role": "editor"}, 200},
			{"non-member cannot update member", "non-member", "PATCH", memberPath, map[string]interface{}{"role": "editor"}, 403},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request(sc.method, sc.path, sc.body, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("AuditLogOperations", func(t *testing.T) {
		scenarios := []struct {
			desc       string
			role       string
			expectCode int
		}{
			{"viewer cannot view audit logs", "viewer", 403},
			{"editor cannot view audit logs", "editor", 403},
			{"admin can view audit logs", "admin", 200},
			{"non-member cannot view audit logs", "non-member", 403},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request("GET", auditPath, nil, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("FileActivityOperations", func(t *testing.T) {
		for _, sc := range []struct {
			desc       string
			role       string
			expectCode int
		}{
			{"viewer cannot view file activity", "viewer", 403},
			{"editor cannot view file activity", "editor", 403},
			{"admin can view file activity", "admin", 200},
			{"non-member cannot view file activity", "non-member", 403},
		} {
			t.Run(sc.desc, func(t *testing.T) {
				rr := env.Request("GET", fileActivityPath, nil, tokens[sc.role])
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("ShareGrantOperations", func(t *testing.T) {
		// Both /shares and /share-links sit behind CanCreateShares, which only
		// editor and admin hold, so listing a project's shares is an
		// editor-level act too, not a read a viewer gets.
		scenarios := []struct {
			desc       string
			role       string
			method     string
			path       string
			body       map[string]interface{}
			expectCode int
		}{
			// List shares
			{"viewer cannot list shares", "viewer", "GET", sharesPath, nil, 403},
			{"editor can list shares", "editor", "GET", sharesPath, nil, 200},
			{"admin can list shares", "admin", "GET", sharesPath, nil, 200},
			{"non-member cannot list shares", "non-member", "GET", sharesPath, nil, 403},

			// Create share
			{"viewer cannot share a folder", "viewer", "POST", sharesPostPath, map[string]interface{}{
				"resource_type": "folder",
				"resource_id":   testFolder.ID.String(),
				"role":          "viewer",
				"subjects":      []map[string]interface{}{{"type": "user", "id": nonMember.ID.String()}},
			}, 403},
			{"viewer cannot create share", "viewer", "POST", sharesPostPath, map[string]interface{}{
				"resource_type": "file",
				"resource_id":   testFile.ID.String(),
				"role":          "viewer",
				"subjects":      []map[string]interface{}{{"type": "user", "id": nonMember.ID.String()}},
			}, 403},
			{"editor can create share", "editor", "POST", sharesPostPath, map[string]interface{}{
				"resource_type": "file",
				"resource_id":   testFile.ID.String(),
				"role":          "viewer",
				"subjects":      []map[string]interface{}{{"type": "user", "id": nonMember.ID.String()}},
			}, 201},
		}

		for _, sc := range scenarios {
			t.Run(sc.desc, func(t *testing.T) {
				token := tokens[sc.role]
				rr := env.Request(sc.method, sc.path, sc.body, token)
				if rr.Code != sc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", sc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})
}

// TestRBACDeleteOperations tests destructive operations separately
// Each test creates fresh resources to avoid interference
func TestRBACDeleteOperations(t *testing.T) {
	t.Parallel()
	t.Run("FileDelete", func(t *testing.T) {
		roles := []struct {
			role       string
			expectCode int
		}{
			{"viewer", 403},
			{"editor", 204},
			{"admin", 204},
			{"non-member", 403},
		}

		for _, tc := range roles {
			t.Run(fmt.Sprintf("%s_delete_file", tc.role), func(t *testing.T) {
				env := testutil.NewTestEnv(t)
				defer env.Close()

				owner := env.CreateUser("owner@test.com", "Owner", true)
				testUser := env.CreateUser(tc.role+"@test.com", tc.role, false)

				project := env.CreateProject(owner, "Delete Test", "delete-test-"+tc.role)
				rootFolder := env.GetRootFolder(project)

				if tc.role != "non-member" {
					var role model.Role
					switch tc.role {
					case "viewer":
						role = model.RoleViewer
					case "editor":
						role = model.RoleEditor
					case "admin":
						role = model.RoleAdmin
					}
					env.AddMember(project.ID, testUser.ID, role)
				}

				testFile := env.CreateFile(rootFolder, owner, "delete-me.txt", []byte("content"))
				token := env.GetToken(testUser)

				path := fmt.Sprintf("/api/v1/projects/%s/files/%s", project.Slug, testFile.ID)
				rr := env.Request("DELETE", path, nil, token)

				if rr.Code != tc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", tc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("FolderDelete", func(t *testing.T) {
		roles := []struct {
			role       string
			expectCode int
		}{
			{"viewer", 403},
			{"editor", 204},
			{"admin", 204},
			{"non-member", 403},
		}

		for _, tc := range roles {
			t.Run(fmt.Sprintf("%s_delete_folder", tc.role), func(t *testing.T) {
				env := testutil.NewTestEnv(t)
				defer env.Close()

				owner := env.CreateUser("owner@test.com", "Owner", true)
				testUser := env.CreateUser(tc.role+"@test.com", tc.role, false)

				project := env.CreateProject(owner, "Delete Test", "delete-folder-"+tc.role)
				rootFolder := env.GetRootFolder(project)

				if tc.role != "non-member" {
					var role model.Role
					switch tc.role {
					case "viewer":
						role = model.RoleViewer
					case "editor":
						role = model.RoleEditor
					case "admin":
						role = model.RoleAdmin
					}
					env.AddMember(project.ID, testUser.ID, role)
				}

				testFolder := env.CreateFolder(project, owner, "delete-me", &rootFolder.ID)
				token := env.GetToken(testUser)

				path := fmt.Sprintf("/api/v1/projects/%s/folders/%s", project.Slug, testFolder.ID)
				rr := env.Request("DELETE", path, nil, token)

				if rr.Code != tc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", tc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})

	t.Run("MemberRemove", func(t *testing.T) {
		roles := []struct {
			role       string
			expectCode int
		}{
			{"viewer", 403},
			{"editor", 403},
			{"admin", 204},
			{"non-member", 403},
		}

		for _, tc := range roles {
			t.Run(fmt.Sprintf("%s_remove_member", tc.role), func(t *testing.T) {
				env := testutil.NewTestEnv(t)
				defer env.Close()

				owner := env.CreateUser("owner@test.com", "Owner", true)
				testUser := env.CreateUser(tc.role+"@test.com", tc.role, false)
				targetUser := env.CreateUser("target@test.com", "Target", false)

				project := env.CreateProject(owner, "Member Test", "member-test-"+tc.role)

				if tc.role != "non-member" {
					var role model.Role
					switch tc.role {
					case "viewer":
						role = model.RoleViewer
					case "editor":
						role = model.RoleEditor
					case "admin":
						role = model.RoleAdmin
					}
					env.AddMember(project.ID, testUser.ID, role)
				}

				// Add target as viewer
				env.AddMember(project.ID, targetUser.ID, model.RoleViewer)

				token := env.GetToken(testUser)
				path := fmt.Sprintf("/api/v1/projects/%s/members/%s", project.Slug, targetUser.ID)
				rr := env.Request("DELETE", path, nil, token)

				if rr.Code != tc.expectCode {
					t.Errorf("Expected %d, got %d. Body: %s", tc.expectCode, rr.Code, rr.Body.String())
				}
			})
		}
	})
}
