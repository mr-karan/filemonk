package e2e

import (
	"context"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestSharedFolderMutations covers renaming and deleting folders through a
// share grant.
//
// The rule under test is the boundary, not the verbs: a grantee has full
// authority inside the share and none over the share itself. So the granted
// folder may be renamed, because a grant binds to a folder id and a rename
// cannot detach it, but it may not be deleted, because that would destroy the
// shared resource and the grantee holds no trash permission to undo it.
func TestSharedFolderMutations(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("folder-mut-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Shared Folder Mutations", "shared-folder-mutations")
	root := env.GetRootFolder(project)

	// /share is granted; /other is its sibling and is granted to nobody.
	shared := env.CreateFolder(project, owner, "share", &root.ID)
	other := env.CreateFolder(project, owner, "other", &root.ID)

	grantee := func(t *testing.T, email string, role model.Role) string {
		t.Helper()

		user := env.CreateUser(email, "Grantee", false)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   shared.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         role,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create %s grant: %v", role, err)
		}
		return env.GetToken(user)
	}

	t.Run("an editor renames a folder below the grant", func(t *testing.T) {
		token := grantee(t, "folder-mut-rename@test.com", model.RoleEditor)
		sub := env.CreateFolder(project, owner, "rename-me", &shared.ID)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+sub.ID.String(),
			map[string]any{"name": "renamed"}, token), http.StatusOK)

		after, err := env.FolderRepo.GetByID(ctx, sub.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if after == nil || after.Name != "renamed" {
			t.Fatalf("rename did not persist: %+v", after)
		}
		if after.Path != shared.Path+"/renamed" {
			t.Errorf("path %q, want %q", after.Path, shared.Path+"/renamed")
		}
	})

	t.Run("a rename rewrites descendant paths", func(t *testing.T) {
		token := grantee(t, "folder-mut-descendants@test.com", model.RoleEditor)
		parent := env.CreateFolder(project, owner, "parent", &shared.ID)
		child := env.CreateFolder(project, owner, "child", &parent.ID)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+parent.ID.String(),
			map[string]any{"name": "parent-renamed"}, token), http.StatusOK)

		after, err := env.FolderRepo.GetByID(ctx, child.ID)
		if err != nil {
			t.Fatalf("failed to reload child: %v", err)
		}
		want := shared.Path + "/parent-renamed/child"
		if after == nil || after.Path != want {
			t.Errorf("child path %+v, want %q", after, want)
		}
	})

	t.Run("an editor deletes a folder below the grant", func(t *testing.T) {
		token := grantee(t, "folder-mut-delete@test.com", model.RoleEditor)
		sub := env.CreateFolder(project, owner, "delete-me", &shared.ID)
		inside := env.CreateFile(sub, owner, "inside.txt", []byte("hello"))

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+sub.ID.String(),
			nil, token), http.StatusNoContent)

		gone, err := env.FolderRepo.GetByID(ctx, sub.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if gone != nil {
			t.Error("delete did not remove the folder")
		}

		// The subtree goes with it, in one act, so it can come back as one.
		file, err := env.FileRepo.GetByID(ctx, inside.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if file != nil {
			t.Error("delete left the folder's contents behind")
		}
	})

	t.Run("an editor renames the granted folder itself", func(t *testing.T) {
		// A grant binds to a folder id, so the rename cannot detach it: the
		// same token still reaches the folder afterwards.
		target := env.CreateFolder(project, owner, "root-rename", &root.ID)
		user := env.CreateUser("folder-mut-root-rename@test.com", "Grantee", false)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   target.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		token := env.GetToken(user)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+target.ID.String(),
			map[string]any{"name": "root-renamed"}, token), http.StatusOK)

		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/folders/"+target.ID.String(),
			nil, token), http.StatusOK)
	})

	t.Run("an editor cannot delete the granted folder", func(t *testing.T) {
		token := grantee(t, "folder-mut-root-delete@test.com", model.RoleEditor)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+shared.ID.String(),
			nil, token), http.StatusForbidden)

		still, err := env.FolderRepo.GetByID(ctx, shared.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if still == nil {
			t.Fatal("a grantee deleted the folder that was shared with them")
		}
	})

	t.Run("viewer and uploader grants cannot touch folders", func(t *testing.T) {
		for _, role := range []model.Role{model.RoleViewer, model.RoleUploader} {
			t.Run(string(role), func(t *testing.T) {
				token := grantee(t, "folder-mut-"+string(role)+"@test.com", role)
				sub := env.CreateFolder(project, owner, "untouchable-"+string(role), &shared.ID)

				env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+sub.ID.String(),
					map[string]any{"name": "nope"}, token), http.StatusForbidden)

				env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+sub.ID.String(),
					nil, token), http.StatusForbidden)

				after, err := env.FolderRepo.GetByID(ctx, sub.ID)
				if err != nil {
					t.Fatalf("failed to reload folder: %v", err)
				}
				if after == nil || after.Name != "untouchable-"+string(role) {
					t.Errorf("%s grant changed a folder: %+v", role, after)
				}
			})
		}
	})

	t.Run("a grant on one folder does not authorise a sibling", func(t *testing.T) {
		token := grantee(t, "folder-mut-containment@test.com", model.RoleEditor)
		outside := env.CreateFolder(project, owner, "outside", &other.ID)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+outside.ID.String(),
			map[string]any{"name": "escape"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+outside.ID.String(),
			nil, token), http.StatusForbidden)

		// A grant deeper than the target is no help either.
		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+root.ID.String(),
			nil, token), http.StatusForbidden)

		if still, err := env.FolderRepo.GetByID(ctx, outside.ID); err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		} else if still == nil {
			t.Error("a grant on /share deleted a folder in /other")
		}
	})
}
