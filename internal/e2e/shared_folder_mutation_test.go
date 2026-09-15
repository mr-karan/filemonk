package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/middleware"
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

// TestSharedFolderMutationChecks covers the two interleavings a permission
// check made before the transaction cannot see.
//
// Both were reported against the first version of this feature, which pinned
// the write to the path it had authorized against. A path is not an identity:
// it can be vacated and reused, and a subtree's contents can change under it.
// The checks now re-resolve authorization inside the mutation, so these tests
// drive the repository directly with the production check and set up the state
// the transaction finds when it takes its lock. An HTTP test cannot reach this:
// it would have to interleave a second request inside the first one's body
// read, and the outer resolution would refuse it first.
func TestSharedFolderMutationChecks(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("mutcheck-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Mutation Checks", "mutation-checks")
	root := env.GetRootFolder(project)

	grant := func(t *testing.T, user *model.User, folderID uuid.UUID) {
		t.Helper()
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   folderID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
	}

	move := func(t *testing.T, folderID, newParentID uuid.UUID) {
		t.Helper()
		f, err := env.FolderRepo.GetByID(ctx, folderID)
		if err != nil || f == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		f.ParentID = &newParentID
		if err := env.FolderRepo.Relocate(ctx, project.ID, f); err != nil {
			t.Fatalf("failed to move folder: %v", err)
		}
	}

	rename := func(t *testing.T, folderID uuid.UUID, name string) {
		t.Helper()
		f, err := env.FolderRepo.GetByID(ctx, folderID)
		if err != nil || f == nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		f.Name = name
		if err := env.FolderRepo.Relocate(ctx, project.ID, f); err != nil {
			t.Fatalf("failed to rename folder: %v", err)
		}
	}

	t.Run("a vacated and reused path does not authorise a rename", func(t *testing.T) {
		// The caller holds editor on S at /share and is renaming T at
		// /share/target. While the request is in flight the owner renames S to
		// /archive, creates an unshared R at /share, and moves T into it. T is
		// at /share/target again, so pinning the write to that path would let
		// the rename land on a folder inside nobody's grant.
		user := env.CreateUser("mutcheck-reuse@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "share", &root.ID)
		target := env.CreateFolder(project, owner, "target", &shared.ID)
		grant(t, user, shared.ID)

		authorizedPath := target.Path
		if authorizedPath != "/share/target" {
			t.Fatalf("fixture path is %q, want /share/target", authorizedPath)
		}

		rename(t, shared.ID, "archive")
		reused := env.CreateFolder(project, owner, "share", &root.ID)
		move(t, target.ID, reused.ID)

		back, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil || back == nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		if back.Path != authorizedPath {
			t.Fatalf("setup did not reuse the path: %q", back.Path)
		}

		check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderRename)
		_, _, err = env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "changed", check)

		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("rename on a reused path: got %v, want DeniedError", err)
		}

		after, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		if after == nil || after.Name != "target" {
			t.Errorf("refused rename still wrote: %+v", after)
		}
	})

	t.Run("a vacated and reused path does not authorise a delete", func(t *testing.T) {
		user := env.CreateUser("mutcheck-reuse-delete@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "dshare", &root.ID)
		target := env.CreateFolder(project, owner, "dtarget", &shared.ID)
		grant(t, user, shared.ID)

		rename(t, shared.ID, "darchive")
		reused := env.CreateFolder(project, owner, "dshare", &root.ID)
		move(t, target.ID, reused.ID)

		err := env.TrashRepo.TrashFolderChecked(ctx, project.ID, target.ID, user.ID,
			handler.SharedFolderDeleteCheck(env.Authorizer, user))

		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("delete on a reused path: got %v, want DeniedError", err)
		}

		if still, err := env.FolderRepo.GetByID(ctx, target.ID); err != nil {
			t.Fatalf("failed to reload target: %v", err)
		} else if still == nil {
			t.Error("refused delete still trashed the folder")
		}
	})

	t.Run("a grant root moved into the subtree is seen by the delete", func(t *testing.T) {
		// The subtree guard used to run before the lock, so a folder shared
		// with the caller in its own right could be relocated into the target
		// after the guard had already looked and found nothing.
		user := env.CreateUser("mutcheck-moved-in@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "mshare", &root.ID)
		container := env.CreateFolder(project, owner, "container", &shared.ID)
		protected := env.CreateFolder(project, owner, "protected", &shared.ID)
		grant(t, user, shared.ID)
		grant(t, user, protected.ID)

		// Not under the container when the request was authorized.
		move(t, protected.ID, container.ID)

		err := env.TrashRepo.TrashFolderChecked(ctx, project.ID, container.ID, user.ID,
			handler.SharedFolderDeleteCheck(env.Authorizer, user))
		if !errors.Is(err, handler.ErrSharedFolderIsGrantRoot) {
			t.Fatalf("delete over a relocated grant root: got %v, want ErrSharedFolderIsGrantRoot", err)
		}

		for _, f := range []*model.Folder{container, protected} {
			still, err := env.FolderRepo.GetByID(ctx, f.ID)
			if err != nil {
				t.Fatalf("failed to reload %s: %v", f.Name, err)
			}
			if still == nil {
				t.Errorf("refused delete still trashed %s", f.Name)
			}
		}
	})

	t.Run("a rename still allowed inside the grant keeps parent and retention", func(t *testing.T) {
		// The check passing must not cost the caller anything else: the write
		// touches the name and the derived path, never the parent or the
		// retention, whoever changed them while the request was in flight.
		user := env.CreateUser("mutcheck-preserve@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "pshare", &root.ID)
		target := env.CreateFolder(project, owner, "ptarget", &shared.ID)
		grant(t, user, shared.ID)

		ttl := 11
		concurrent, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil || concurrent == nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		concurrent.DefaultTTLDays = &ttl
		if err := env.FolderRepo.Relocate(ctx, project.ID, concurrent); err != nil {
			t.Fatalf("failed to set retention: %v", err)
		}

		check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderRename)
		newPath, _, err := env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "ptarget-renamed", check)
		if err != nil {
			t.Fatalf("rename inside the grant failed: %v", err)
		}
		if newPath != shared.Path+"/ptarget-renamed" {
			t.Errorf("new path %q, want %q", newPath, shared.Path+"/ptarget-renamed")
		}

		after, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		if after == nil || after.DefaultTTLDays == nil || *after.DefaultTTLDays != ttl {
			t.Errorf("rename reverted retention to %v, want %d", after.DefaultTTLDays, ttl)
		}
		if after.ParentID == nil || *after.ParentID != shared.ID {
			t.Errorf("rename changed the parent: %+v", after.ParentID)
		}
	})
}
