package e2e

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/jobs"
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

func TestPurgedItemsDoNotKeepARoleInUse(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("purged-owner@test.com", "Owner", true)
	reader := env.CreateUser("purged-reader@test.com", "Reader", false)
	token := env.GetToken(owner)
	project := env.CreateProject(owner, "Purged shares", "purged-shares")
	root := env.GetRootFolder(project)
	base := "/api/v1/projects/" + project.Slug

	purge := func(t *testing.T, id uuid.UUID) {
		env.AssertStatus(env.Request(http.MethodDelete, base+"/trash/"+id.String(), nil, token), http.StatusNoContent)
	}
	expire := func(t *testing.T, _ uuid.UUID) {
		deletedAt := time.Now().AddDate(0, 0, -60)
		for _, table := range []string{"files", "folders"} {
			if _, err := env.DB.Pool.Exec(t.Context(), `UPDATE `+table+` SET deleted_at = $1 WHERE deleted_at IS NOT NULL`, deletedAt); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := jobs.NewTTLReaperJob(env.Tree, env.Settings.TrashRetentionDays, slog.New(slog.DiscardHandler)).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, slug string
		kind       model.ResourceType
		purge      func(*testing.T, uuid.UUID)
	}{
		{"file purged from the trash", "file_purge", model.ResourceTypeFile, purge},
		{"folder purged from the trash", "folder_purge", model.ResourceTypeFolder, purge},
		{"file past its retention", "file_expiry", model.ResourceTypeFile, expire},
		{"folder past its retention", "folder_expiry", model.ResourceTypeFolder, expire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := env.CreateFolder(project, owner, tc.slug, &root.ID)
			child := env.CreateFolder(project, owner, "child", &folder.ID)
			file := env.CreateFile(child, owner, "shared.txt", []byte("shared"))
			shared := map[uuid.UUID]model.ResourceType{file.ID: model.ResourceTypeFile}
			entry, path := file.ID, "/files/"
			if tc.kind == model.ResourceTypeFolder {
				entry, path = folder.ID, "/folders/"
				shared[folder.ID], shared[child.ID] = model.ResourceTypeFolder, model.ResourceTypeFolder
			}
			role := createRole(t, env, token, map[string]any{
				"slug": tc.slug, "scope": "share", "display_name": tc.name, "permissions": []string{"folder.read", "file.read"},
			})
			for id, kind := range shared {
				if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
					ProjectID: project.ID, ResourceType: kind, ResourceID: id,
					SubjectType: model.ShareSubjectUser, SubjectID: reader.ID, Role: model.Role(role.Slug), CreatedBy: owner.ID,
				}); err != nil {
					t.Fatal(err)
				}
				if err := env.ShareLinkRepo.Create(t.Context(), &model.ShareLink{
					Token: id.String(), ResourceType: kind, ResourceID: id, CreatedBy: owner.ID,
				}, nil); err != nil {
					t.Fatal(err)
				}
			}
			deleteRole := func(want int) {
				t.Helper()
				env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/admin/roles/"+role.ID.String(), nil, token), want)
			}

			env.AssertStatus(env.Request(http.MethodDelete, base+path+entry.String(), nil, token), http.StatusNoContent)
			deleteRole(http.StatusConflict) // Restoring the item brings its shares back.
			tc.purge(t, entry)

			for _, table := range []string{"share_grants", "share_links"} {
				var left int
				if err := env.DB.Pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE project_id = $1`, project.ID).Scan(&left); err != nil {
					t.Fatal(err)
				}
				if left != 0 {
					t.Errorf("%s keeps %d rows of purged items", table, left)
				}
			}
			deleteRole(http.StatusNoContent)
		})
	}

	t.Run("grant left behind by an earlier release", func(t *testing.T) {
		role := createRole(t, env, token, map[string]any{
			"slug": "leftover", "scope": "share", "display_name": "Leftover", "permissions": []string{"file.read"},
		})
		if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
			ProjectID: project.ID, ResourceType: model.ResourceTypeFile, ResourceID: uuid.New(),
			SubjectType: model.ShareSubjectUser, SubjectID: reader.ID, Role: model.Role(role.Slug), CreatedBy: owner.ID,
		}); err != nil {
			t.Fatal(err)
		}
		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/admin/roles/"+role.ID.String(), nil, token), http.StatusNoContent)
	})
}

// Only a purge removes shares. An item that is live, or in the trash and later
// restored, keeps them, also while something else is purged.
func TestSharesSurviveTheTrash(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("kept-owner@test.com", "Owner", true)
	reader := env.CreateUser("kept-reader@test.com", "Reader", false)
	token, readerToken := env.GetToken(owner), env.GetToken(reader)
	project := env.CreateProject(owner, "Kept shares", "kept-shares")
	root := env.GetRootFolder(project)
	base := "/api/v1/projects/" + project.Slug

	folder := env.CreateFolder(project, owner, "folder", &root.ID)
	child := env.CreateFolder(project, owner, "child", &folder.ID)
	inside := env.CreateFile(child, owner, "inside.txt", []byte("inside"))
	file := env.CreateFile(root, owner, "file.txt", []byte("file"))
	live := env.CreateFile(root, owner, "live.txt", []byte("live"))
	purged := env.CreateFile(root, owner, "purged.txt", []byte("purged"))

	type item struct {
		id   uuid.UUID
		kind model.ResourceType
	}
	kept := []item{
		{folder.ID, model.ResourceTypeFolder}, {child.ID, model.ResourceTypeFolder}, {inside.ID, model.ResourceTypeFile},
		{file.ID, model.ResourceTypeFile}, {live.ID, model.ResourceTypeFile},
	}
	for _, shared := range append(kept, item{purged.ID, model.ResourceTypeFile}) {
		if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
			ProjectID: project.ID, ResourceType: shared.kind, ResourceID: shared.id,
			SubjectType: model.ShareSubjectUser, SubjectID: reader.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
		}); err != nil {
			t.Fatal(err)
		}
		if err := env.ShareLinkRepo.Create(t.Context(), &model.ShareLink{
			Token: shared.id.String(), ResourceType: shared.kind, ResourceID: shared.id, CreatedBy: owner.ID,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	shares := func(id uuid.UUID) (grants, links int) {
		t.Helper()
		if err := env.DB.Pool.QueryRow(t.Context(), `SELECT
			(SELECT COUNT(*) FROM share_grants WHERE resource_id = $1),
			(SELECT COUNT(*) FROM share_links WHERE resource_id = $1)`, id).Scan(&grants, &links); err != nil {
			t.Fatal(err)
		}
		return grants, links
	}

	for _, path := range []string{"/files/" + file.ID.String(), "/files/" + purged.ID.String(), "/folders/" + folder.ID.String()} {
		env.AssertStatus(env.Request(http.MethodDelete, base+path, nil, token), http.StatusNoContent)
	}
	env.AssertStatus(env.Request(http.MethodDelete, base+"/trash/"+purged.ID.String(), nil, token), http.StatusNoContent)
	if grants, links := shares(purged.ID); grants != 0 || links != 0 {
		t.Errorf("the purged file keeps %d grants and %d links", grants, links)
	}
	// A purge of an item that is not in the trash is refused as a whole.
	env.AssertStatus(env.Request(http.MethodDelete, base+"/trash/"+live.ID.String(), nil, token), http.StatusNotFound)

	for _, id := range []uuid.UUID{file.ID, folder.ID} {
		if res := env.Request(http.MethodPost, base+"/trash/"+id.String()+"/restore", nil, token); res.Code != http.StatusOK {
			t.Fatalf("restore returned %d: %s", res.Code, res.Body.String())
		}
	}
	for _, shared := range kept {
		if grants, links := shares(shared.id); grants != 1 || links != 1 {
			t.Errorf("%s %s has %d grants and %d links after the restore, want 1 and 1", shared.kind, shared.id, grants, links)
		}
		if shared.kind == model.ResourceTypeFile {
			env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/files/"+shared.id.String()+"/download", nil, readerToken), http.StatusOK)
		}
	}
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
