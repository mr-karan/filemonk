package e2e

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestTrashedGrantConfersNothing covers a grant whose folder has been trashed.
//
// Trashing keeps a folder's path, and the unique index over paths covers only
// live rows, so the path can be taken by a new folder afterwards. The inherited
// grant branch matched the granted folder by id but never required it to be
// live, so the old grant went on matching whatever later occupied its path.
func TestTrashedGrantConfersNothing(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("trashed-grant-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Trashed Grant", "trashed-grant")
	root := env.GetRootFolder(project)

	user := env.CreateUser("trashed-grant-grantee@test.com", "Grantee", false)
	shared := env.CreateFolder(project, owner, "share", &root.ID)
	target := env.CreateFolder(project, owner, "target", &shared.ID)
	elsewhere := env.CreateFolder(project, owner, "elsewhere", &root.ID)

	if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
		ProjectID:    project.ID,
		ResourceType: model.ResourceTypeFolder,
		ResourceID:   shared.ID,
		SubjectType:  model.ShareSubjectUser,
		SubjectID:    user.ID,
		Role:         model.RoleEditor,
		CreatedBy:    owner.ID,
	}); err != nil {
		t.Fatalf("failed to create grant: %v", err)
	}

	// Move the target out, trash the granted folder, then let a new unshared
	// folder take the vacated path and move the target back under it.
	tgt, err := env.FolderRepo.GetByID(ctx, target.ID)
	if err != nil || tgt == nil {
		t.Fatalf("failed to reload target: %v", err)
	}
	tgt.ParentID = &elsewhere.ID
	if err := env.FolderRepo.Relocate(ctx, project.ID, tgt); err != nil {
		t.Fatalf("failed to move target out: %v", err)
	}

	if err := env.TrashRepo.TrashFolder(ctx, project.ID, shared.ID, owner.ID); err != nil {
		t.Fatalf("failed to trash the granted folder: %v", err)
	}

	reused := env.CreateFolder(project, owner, "share", &root.ID)
	tgt, err = env.FolderRepo.GetByID(ctx, target.ID)
	if err != nil || tgt == nil {
		t.Fatalf("failed to reload target: %v", err)
	}
	tgt.ParentID = &reused.ID
	if err := env.FolderRepo.Relocate(ctx, project.ID, tgt); err != nil {
		t.Fatalf("failed to move target back: %v", err)
	}

	back, err := env.FolderRepo.GetByID(ctx, target.ID)
	if err != nil || back == nil {
		t.Fatalf("failed to reload target: %v", err)
	}
	if back.Path != "/share/target" {
		t.Fatalf("setup did not reuse the path: %q", back.Path)
	}

	// The grant now points at a trashed folder, so it confers nothing.
	check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderRename)
	_, _, err = env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "changed", check)

	var denied *authorization.DeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("rename under a trashed grant: got %v, want DeniedError", err)
	}

	after, err := env.FolderRepo.GetByID(ctx, target.ID)
	if err != nil {
		t.Fatalf("failed to reload target: %v", err)
	}
	if after == nil || after.Name != "target" {
		t.Errorf("refused rename still wrote: %+v", after)
	}
}

// TestWebDAVHonoursTheGrantRootRule covers the other surface that reaches a
// folder through a share.
//
// WebDAV authorizes folder.delete against the folder resource, which unions
// project and share permissions, so a project viewer who also holds an editor
// grant gets folder.delete on the granted folder. It then trashed it with none
// of the rules the /shared endpoints apply.
func TestWebDAVHonoursTheGrantRootRule(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("dav-grant-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "DAV Grant Root", "dav-grant-root")
	root := env.GetRootFolder(project)
	shared := env.CreateFolder(project, owner, "secure-share", &root.ID)

	davDelete := func(t *testing.T, email, pat, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/dav/"+project.Slug+"/"+path, nil)
		req.SetBasicAuth(email, pat)
		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)
		return w
	}

	t.Run("a viewer with an editor grant cannot delete the grant root", func(t *testing.T) {
		user := env.CreateUser("dav-grant-viewer@test.com", "Viewer", false)
		env.AddMember(project.ID, user.ID, model.RoleViewer)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   shared.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}

		_, pat, err := env.PATRepo.Create(ctx, user.ID, "webdav", nil)
		if err != nil {
			t.Fatalf("failed to create a token: %v", err)
		}

		if w := davDelete(t, user.Email, pat, "secure-share"); w.Code != http.StatusForbidden {
			t.Errorf("DELETE of the grant root returned %d, want 403: %s", w.Code, w.Body.String())
		}

		still, err := env.FolderRepo.GetByID(ctx, shared.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if still == nil {
			t.Fatal("WebDAV deleted the folder that was shared with the caller")
		}
	})

	t.Run("a project editor holding a grant is not blocked by the rule", func(t *testing.T) {
		// The rule exists to stop a grantee destroying the thing shared with
		// them. Someone with folder.delete over the project is not that, and
		// could delete it through the REST route anyway.
		disposable := env.CreateFolder(project, owner, "disposable", &root.ID)

		user := env.CreateUser("dav-grant-editor@test.com", "Editor", false)
		env.AddMember(project.ID, user.ID, model.RoleEditor)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   disposable.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}

		_, pat, err := env.PATRepo.Create(ctx, user.ID, "webdav", nil)
		if err != nil {
			t.Fatalf("failed to create a token: %v", err)
		}

		if w := davDelete(t, user.Email, pat, "disposable"); w.Code != http.StatusNoContent {
			t.Errorf("DELETE by a project editor returned %d, want 204: %s", w.Code, w.Body.String())
		}

		gone, err := env.FolderRepo.GetByID(ctx, disposable.ID)
		if err != nil {
			t.Fatalf("failed to reload folder: %v", err)
		}
		if gone != nil {
			t.Error("the project editor's delete did not land")
		}
	})

	t.Run("an uploader grant cannot overwrite by COPY", func(t *testing.T) {
		// Locks in behaviour that already held: the COPY overwrite branch
		// authorizes file.delete on the destination, so an uploader tier cannot
		// make a file's contents disappear by copying over it. The fix in this
		// area is the transactional half, covered by the lock-wait suite.
		user := env.CreateUser("dav-copy-uploader@test.com", "Uploader", false)
		env.AddMember(project.ID, user.ID, model.RoleViewer)

		drop := env.CreateFolder(project, owner, "copy-drop", &root.ID)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   drop.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleUploader,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}

		source := env.CreateFile(drop, owner, "incoming.txt", []byte("new bytes"))
		victim := env.CreateFile(drop, owner, "existing.txt", []byte("original bytes"))

		_, pat, err := env.PATRepo.Create(ctx, user.ID, "webdav", nil)
		if err != nil {
			t.Fatalf("failed to create a token: %v", err)
		}

		req := httptest.NewRequest("COPY", "/dav/"+project.Slug+"/copy-drop/incoming.txt", nil)
		req.Header.Set("Destination", "/dav/"+project.Slug+"/copy-drop/existing.txt")
		req.Header.Set("Overwrite", "T")
		req.SetBasicAuth(user.Email, pat)
		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("COPY overwrite by an uploader returned %d, want 403: %s", w.Code, w.Body.String())
		}

		after, err := env.FileRepo.GetByID(ctx, victim.ID)
		if err != nil {
			t.Fatalf("failed to reload the target: %v", err)
		}
		if after == nil || after.SizeBytes != int64(len("original bytes")) {
			t.Errorf("the uploader overwrote a file it cannot delete: %+v", after)
		}
		_ = source
	})

	_ = handler.ErrFolderIsGrantRoot
}
