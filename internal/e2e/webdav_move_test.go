package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func davMove(env *testutil.TestEnv, project *model.Project, user *model.User, pat, source, destination, overwrite string) *httptest.ResponseRecorder {
	prefix := "/dav/" + project.Slug
	req := httptest.NewRequest("MOVE", prefix+source, nil)
	req.SetBasicAuth(user.Email, pat)
	req.Header.Set("Destination", prefix+destination)
	req.Header.Set("Overwrite", overwrite)
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	return response
}

func davMovePAT(t *testing.T, env *testutil.TestEnv, user *model.User) string {
	t.Helper()
	_, pat, err := env.PATRepo.Create(context.Background(), user.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pat
}

func addDAVMoveRole(t *testing.T, env *testutil.TestEnv, project *model.Project, user *model.User, slug string, permissions ...string) {
	t.Helper()
	ctx := context.Background()
	role, err := env.AuthorizationRepo.CreateRole(ctx, repository.RoleDefinition{
		Slug: slug, Scope: "project", DisplayName: slug, Permissions: append([]string{"project.read"}, permissions...),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.AddMember(project.ID, user.ID, model.RoleViewer)
	if err := env.MemberRepo.UpdateRoleID(ctx, project.ID, user.ID, role.ID, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWebDAVMoveRequiresPermissionsForChangedFields(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("dav-move-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Move permissions", "move-permissions")
	root := env.GetRootFolder(project)
	env.CreateFolder(project, owner, "parent", &root.ID)

	mover := env.CreateUser("dav-mover@test.com", "Mover", false)
	renamer := env.CreateUser("dav-renamer@test.com", "Renamer", false)
	addDAVMoveRole(t, env, project, mover, "mover", "file.move", "folder.move")
	addDAVMoveRole(t, env, project, renamer, "renamer", "file.rename", "folder.rename")
	movePAT := davMovePAT(t, env, mover)
	renamePAT := davMovePAT(t, env, renamer)

	for _, tc := range []struct {
		name, source, dest string
		folder             bool
		user               *model.User
		pat                string
		status             int
	}{
		{"move-only cannot rename a file", "file-a.txt", "/denied.txt", false, mover, movePAT, http.StatusForbidden},
		{"move-only cannot rename a folder", "folder-a", "/denied-folder", true, mover, movePAT, http.StatusForbidden},
		{"rename-only cannot move a file", "file-b.txt", "/parent/file-b.txt", false, renamer, renamePAT, http.StatusForbidden},
		{"rename-only cannot move a folder", "folder-b", "/parent/folder-b", true, renamer, renamePAT, http.StatusForbidden},
		{"rename-only can rename a file", "file-c.txt", "/renamed.txt", false, renamer, renamePAT, http.StatusCreated},
		{"rename-only can rename a folder", "folder-c", "/renamed-folder", true, renamer, renamePAT, http.StatusCreated},
		{"move-only can move a file", "file-d.txt", "/parent/file-d.txt", false, mover, movePAT, http.StatusCreated},
		{"move-only can move a folder", "folder-d", "/parent/folder-d", true, mover, movePAT, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.folder {
				env.CreateFolder(project, owner, tc.source, &root.ID)
			} else {
				env.CreateFile(root, owner, tc.source, []byte("source"))
			}
			response := davMove(env, project, tc.user, tc.pat, "/"+tc.source, tc.dest, "F")
			if response.Code != tc.status {
				t.Fatalf("MOVE returned %d, want %d: %s", response.Code, tc.status, response.Body)
			}
		})
	}
}

func TestWebDAVMovePreservesDestinationOnFailure(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()
	owner := env.CreateUser("dav-move-atomic@test.com", "Owner", true)
	project := env.CreateProject(owner, "Move failure", "move-failure")
	root := env.GetRootFolder(project)
	pat := davMovePAT(t, env, owner)

	t.Run("invalid name cannot trash the target", func(t *testing.T) {
		source := env.CreateFolder(project, owner, "source", &root.ID)
		target := env.CreateFolder(project, owner, "old\\name", &root.ID)
		response := davMove(env, project, owner, pat, source.Path, "/old%5Cname", "T")
		if response.Code != http.StatusBadRequest {
			t.Errorf("MOVE to an invalid name returned %d, want 400", response.Code)
		}
		current, err := env.Tree.GetFolder(ctx, target.ID)
		if err != nil || current == nil {
			t.Fatalf("invalid MOVE removed the destination: %+v, %v", current, err)
		}
	})

	t.Run("cycle cannot trash the target", func(t *testing.T) {
		source := env.CreateFolder(project, owner, "ancestor", &root.ID)
		parent := env.CreateFolder(project, owner, "child", &source.ID)
		target := env.CreateFile(parent, owner, "target", []byte("keep me"))
		response := davMove(env, project, owner, pat, source.Path, parent.Path+"/"+target.Name, "T")
		if response.Code != http.StatusConflict {
			t.Errorf("cyclic MOVE returned %d, want 409", response.Code)
		}
		current, err := env.Tree.GetFile(ctx, target.ID)
		if err != nil || current == nil {
			t.Fatalf("cyclic MOVE removed the destination: %+v, %v", current, err)
		}
	})

	t.Run("target renamed while move waits stays live", func(t *testing.T) {
		source := env.CreateFolder(project, owner, "waiting", &root.ID)
		target := env.CreateFile(root, owner, "rename-target", []byte("keep me"))
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return davMove(env, project, owner, pat, source.Path, "/"+target.Name, "T")
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE files SET name = 'moved-target' WHERE id = $1", target.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusPreconditionFailed {
			t.Errorf("MOVE against a renamed target returned %d, want 412", response.Code)
		}
		current, err := env.Tree.GetFile(ctx, target.ID)
		if err != nil || current == nil || current.Name != "moved-target" {
			t.Fatalf("MOVE removed the concurrently renamed target: %+v, %v", current, err)
		}
	})

	t.Run("target renamed while a version overwrite waits stays live", func(t *testing.T) {
		source := env.CreateFile(root, owner, "version-source", []byte("source"))
		target := env.CreateFile(root, owner, "version-target", []byte("keep me"))
		response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
			return davMove(env, project, owner, pat, "/"+source.Name, "/"+target.Name, "T")
		}, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "UPDATE files SET name = 'moved-version-target' WHERE id = $1", target.ID); err != nil {
				t.Fatal(err)
			}
		})
		if response.Code != http.StatusPreconditionFailed {
			t.Errorf("version overwrite of a renamed target returned %d, want 412", response.Code)
		}
		current, err := env.Tree.GetFile(ctx, target.ID)
		if err != nil || current == nil || current.RevisionID != target.RevisionID {
			t.Errorf("MOVE overwrote the concurrently renamed target: %+v, %v", current, err)
		}
		stillLive, err := env.Tree.GetFile(ctx, source.ID)
		if err != nil || stillLive == nil {
			t.Fatalf("rejected MOVE did not preserve its source: %+v, %v", stillLive, err)
		}
	})

	t.Run("successful overwrite trashes the target", func(t *testing.T) {
		source := env.CreateFolder(project, owner, "replace", &root.ID)
		target := env.CreateFile(root, owner, "replace-target", []byte("old"))
		response := davMove(env, project, owner, pat, source.Path, "/"+target.Name, "T")
		if response.Code != http.StatusNoContent {
			t.Fatalf("overwrite returned %d: %s", response.Code, response.Body)
		}
		current, err := env.Tree.GetFolderByPath(ctx, project.ID, "/"+target.Name)
		if err != nil || current == nil || current.ID != source.ID {
			t.Fatalf("overwrite did not place the source: %+v, %v", current, err)
		}
		old, err := env.Tree.GetFile(ctx, target.ID)
		if err != nil || old != nil {
			t.Fatalf("overwritten file is still live: %+v, %v", old, err)
		}
	})
}

func TestWebDAVMoveRechecksShareAuthorityAfterLock(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	ctx := context.Background()
	owner := env.CreateUser("dav-move-share-owner@test.com", "Owner", true)
	user := env.CreateUser("dav-move-share-editor@test.com", "Editor", false)
	project := env.CreateProject(owner, "Shared move", "shared-move")
	root := env.GetRootFolder(project)
	addDAVMoveRole(t, env, project, user, "mover-with-share", "file.move", "folder.move")
	pat := davMovePAT(t, env, user)
	shared := env.CreateFolder(project, owner, "shared", &root.ID)
	outside := env.CreateFolder(project, owner, "outside", &root.ID)
	if err := env.CreateShareGrant(ctx, &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: shared.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: user.ID, Role: model.RoleEditor, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"file", "folder"} {
		t.Run(name, func(t *testing.T) {
			holder := env.CreateFolder(project, owner, name+"-holder", &shared.ID)
			if name == "file" {
				env.CreateFile(holder, owner, "source", []byte("keep me"))
			} else {
				env.CreateFolder(project, owner, "source", &holder.ID)
			}
			response := requestDuringEntryMutation(t, env, project.ID, func() *httptest.ResponseRecorder {
				return davMove(env, project, user, pat, holder.Path+"/source", holder.Path+"/renamed", "F")
			}, func(tx pgx.Tx) {
				if _, err := tx.Exec(ctx, `UPDATE folders SET parent_id = $1, path = $2 WHERE id = $3`,
					outside.ID, outside.Path+"/"+holder.Name, holder.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, `UPDATE folders SET path = $1 WHERE parent_id = $2`,
					outside.Path+"/"+holder.Name+"/source", holder.ID); err != nil {
					t.Fatal(err)
				}
			})
			if response.Code != http.StatusForbidden {
				t.Fatalf("MOVE after source left the grant returned %d, want 403: %s", response.Code, response.Body)
			}
		})
	}
}
