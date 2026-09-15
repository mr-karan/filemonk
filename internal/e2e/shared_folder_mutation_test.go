package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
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

	t.Run("deleting a parent cannot take a nested grant root with it", func(t *testing.T) {
		// U reaches /share/container through the editor grant on /share, and
		// /share/container/protected was shared with U in its own right.
		// Deleting the container would trash protected, which U is refused
		// directly, so the guard has to look at the whole subtree.
		user := env.CreateUser("folder-mut-nested@test.com", "Grantee", false)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   shared.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create outer grant: %v", err)
		}

		container := env.CreateFolder(project, owner, "container", &shared.ID)
		protected := env.CreateFolder(project, owner, "protected", &container.ID)

		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   protected.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create inner grant: %v", err)
		}
		token := env.GetToken(user)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+protected.ID.String(),
			nil, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+container.ID.String(),
			nil, token), http.StatusForbidden)

		for _, f := range []*model.Folder{container, protected} {
			still, err := env.FolderRepo.GetByID(ctx, f.ID)
			if err != nil {
				t.Fatalf("failed to reload %s: %v", f.Name, err)
			}
			if still == nil {
				t.Errorf("deleting the container removed %s", f.Name)
			}
		}

		// A sibling with no grant under it is still deletable, so the guard
		// has not simply frozen the whole share.
		plain := env.CreateFolder(project, owner, "plain-container", &shared.ID)
		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/folders/"+plain.ID.String(),
			nil, token), http.StatusNoContent)
	})

	t.Run("a rename preserves parent and retention", func(t *testing.T) {
		// Behaviour lock for the ordinary case, not a regression test: with no
		// concurrent change the old handler passed this too, because it wrote
		// back the same values it had just read. TestFolderRenameWithinGuards
		// is the one that opens the window where those values go stale.
		token := grantee(t, "folder-mut-preserve@test.com", model.RoleEditor)
		sub := env.CreateFolder(project, owner, "preserve-me", &shared.ID)

		ttl := 9
		sub.DefaultTTLDays = &ttl
		if err := env.FolderRepo.Relocate(ctx, project.ID, sub); err != nil {
			t.Fatalf("failed to set retention: %v", err)
		}

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+sub.ID.String(),
			map[string]any{"name": "preserved"}, token), http.StatusOK)

		after, err := env.FolderRepo.GetByID(ctx, sub.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if after == nil || after.Name != "preserved" {
			t.Fatalf("rename did not persist: %+v", after)
		}
		if after.ParentID == nil || *after.ParentID != shared.ID {
			t.Errorf("rename changed the parent: %+v", after.ParentID)
		}
		if after.DefaultTTLDays == nil || *after.DefaultTTLDays != ttl {
			t.Errorf("rename reset retention to %v, want %d", after.DefaultTTLDays, ttl)
		}
	})

	t.Run("a rename of a folder that moved is refused", func(t *testing.T) {
		// A folder moved out of the share before the request starts is refused
		// by the outer containment check, so this returns 403 rather than the
		// 409 the expected-path guard produces. It covers the ordinary case;
		// the guard itself is exercised in TestFolderRenameWithinGuards, which
		// is the only place the stale window can be opened deterministically.
		token := grantee(t, "folder-mut-moved@test.com", model.RoleEditor)
		sub := env.CreateFolder(project, owner, "will-move", &shared.ID)

		moved, err := env.FolderRepo.GetByID(ctx, sub.ID)
		if err != nil || moved == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		moved.ParentID = &other.ID
		if err := env.FolderRepo.Relocate(ctx, project.ID, moved); err != nil {
			t.Fatalf("failed to move folder: %v", err)
		}

		// Out of the share entirely now, so the request cannot even resolve a
		// role for it, let alone drag it back.
		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/folders/"+sub.ID.String(),
			map[string]any{"name": "dragged-back"}, token), http.StatusForbidden)

		after, err := env.FolderRepo.GetByID(ctx, sub.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if after == nil || after.Path != other.Path+"/will-move" {
			t.Errorf("folder did not stay where it was moved: %+v", after)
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

// TestFolderRenameWithinGuards drives the repository directly, because the two
// defects it covers live in the window between a handler's permission check and
// its transaction. An HTTP test cannot open that window deterministically: it
// would have to interleave a second request inside the first one's body read.
//
// Both guards are checked against a change made after the caller's snapshot,
// which is exactly what the race produces.
func TestFolderRenameWithinGuards(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("rename-guard-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Rename Guards", "rename-guards")
	root := env.GetRootFolder(project)
	inside := env.CreateFolder(project, owner, "inside", &root.ID)
	outside := env.CreateFolder(project, owner, "outside", &root.ID)

	t.Run("a stale path is refused", func(t *testing.T) {
		target := env.CreateFolder(project, owner, "stale", &inside.ID)
		authorizedPath := target.Path

		// Someone moves it out from under the caller.
		moved, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil || moved == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		moved.ParentID = &outside.ID
		if err := env.FolderRepo.Relocate(ctx, project.ID, moved); err != nil {
			t.Fatalf("failed to move folder: %v", err)
		}

		_, _, err = env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "renamed", authorizedPath)
		if !errors.Is(err, repository.ErrFolderMoved) {
			t.Fatalf("stale path: got %v, want ErrFolderMoved", err)
		}

		// Nothing was written, and above all the folder was not dragged back
		// under the path the caller had been authorized for.
		after, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if after == nil || after.Path != outside.Path+"/stale" {
			t.Fatalf("refused rename still moved the folder: %+v", after)
		}
	})

	t.Run("a rename keeps a retention set after the caller's snapshot", func(t *testing.T) {
		target := env.CreateFolder(project, owner, "retention", &inside.ID)

		// The caller's snapshot: no retention. Relocate would write this back.
		snapshot, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil || snapshot == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if snapshot.DefaultTTLDays != nil {
			t.Fatalf("fixture already has retention: %+v", snapshot.DefaultTTLDays)
		}

		// The owner sets retention while the caller's request is in flight.
		ttl := 11
		concurrent, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil || concurrent == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		concurrent.DefaultTTLDays = &ttl
		if err := env.FolderRepo.Relocate(ctx, project.ID, concurrent); err != nil {
			t.Fatalf("failed to set retention: %v", err)
		}

		if _, _, err := env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "retention-renamed", snapshot.Path); err != nil {
			t.Fatalf("rename failed: %v", err)
		}

		after, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if after == nil || after.Name != "retention-renamed" {
			t.Fatalf("rename did not persist: %+v", after)
		}
		if after.DefaultTTLDays == nil || *after.DefaultTTLDays != ttl {
			t.Errorf("rename reverted retention to %v, want %d", after.DefaultTTLDays, ttl)
		}
		if after.ParentID == nil || *after.ParentID != inside.ID {
			t.Errorf("rename changed the parent: %+v", after.ParentID)
		}
	})
}
