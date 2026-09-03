package e2e

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestSharedWriteAccess covers writing through a share grant: a user who is
// not a member of the project, holding a grant on one folder inside it.
//
// The point of the whole feature is that this is the *only* access they get,
// so each case checks both halves — what the tier allows, and what it does
// not. The containment case (a grant on /a is no help in /b) is the property
// that makes a share safe to hand to another team at all.
func TestSharedWriteAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("write-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Shared Writes", "shared-writes")
	root := env.GetRootFolder(project)

	// /a is shared; /b is its sibling and is shared with nobody.
	folderA := env.CreateFolder(project, owner, "a", &root.ID)
	folderB := env.CreateFolder(project, owner, "b", &root.ID)

	// grantee creates a user with a grant of the given role on /a, and returns
	// their bearer token. Each tier gets its own account so one test's grant
	// cannot raise another's.
	grantee := func(t *testing.T, email string, role model.Role) string {
		t.Helper()

		user := env.CreateUser(email, "Grantee", false)
		grant := &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   folderA.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         role,
			CreatedBy:    owner.ID,
		}
		if err := env.ShareGrantRepo.Create(ctx, grant); err != nil {
			t.Fatalf("failed to create %s grant: %v", role, err)
		}

		// A membership would make the whole test meaningless, so assert there
		// isn't one rather than assume.
		if member, err := env.MemberRepo.Get(ctx, project.ID, user.ID); err != nil {
			t.Fatalf("failed to check membership: %v", err)
		} else if member != nil {
			t.Fatalf("grantee %s must not be a project member", email)
		}

		return env.GetToken(user)
	}

	upload := func(folderID uuid.UUID, name string, content []byte, token string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatalf("failed to build form: %v", err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatalf("failed to write part: %v", err)
		}
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/shared/folders/"+folderID.String()+"/files", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+token)

		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, req)
		return w
	}

	t.Run("a viewer grant cannot write", func(t *testing.T) {
		token := grantee(t, "write-viewer@test.com", model.RoleViewer)
		file := env.CreateFile(folderA, owner, "viewer-target.txt", []byte("hello"))

		if got := upload(folderA.ID, "nope.txt", []byte("x"), token); got.Code != http.StatusForbidden {
			t.Errorf("upload: expected 403, got %d: %s", got.Code, got.Body.String())
		}

		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/shared/folders/"+folderA.ID.String()+"/folders",
			map[string]any{"name": "nope"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/files/"+file.ID.String(),
			map[string]any{"name": "renamed.txt"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/files/"+file.ID.String(),
			nil, token), http.StatusForbidden)

		// Reading is still what a viewer grant is for.
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/files/"+file.ID.String(), nil, token), http.StatusOK)
	})

	t.Run("an uploader grant can add but not remove", func(t *testing.T) {
		token := grantee(t, "write-uploader@test.com", model.RoleUploader)
		existing := env.CreateFile(folderA, owner, "uploader-target.txt", []byte("hello"))

		if got := upload(folderA.ID, "uploaded.txt", []byte("payload"), token); got.Code != http.StatusCreated {
			t.Fatalf("upload: expected 201, got %d: %s", got.Code, got.Body.String())
		}

		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/shared/folders/"+folderA.ID.String()+"/folders",
			map[string]any{"name": "uploader-sub"}, token), http.StatusCreated)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/files/"+existing.ID.String(),
			map[string]any{"name": "taken-over.txt"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/files/"+existing.ID.String(),
			nil, token), http.StatusForbidden)

		// The file it could not rename or delete is untouched.
		after, err := env.FileRepo.GetByID(ctx, existing.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if after == nil || after.Name != "uploader-target.txt" {
			t.Errorf("uploader changed a file it should not have: %+v", after)
		}

		// The upload landed where it was meant to, and is attributed to the
		// grantee rather than to whoever shared the folder.
		files, err := env.FileRepo.ListByFolder(ctx, folderA.ID)
		if err != nil {
			t.Fatalf("failed to list folder: %v", err)
		}
		found := false
		for _, f := range files {
			if f.Name == "uploaded.txt" {
				found = true
				if f.SizeBytes != int64(len("payload")) {
					t.Errorf("stored size %d, want %d", f.SizeBytes, len("payload"))
				}
			}
		}
		if !found {
			t.Error("uploaded file is not in the shared folder")
		}
	})

	t.Run("an editor grant can upload, rename and delete", func(t *testing.T) {
		token := grantee(t, "write-editor@test.com", model.RoleEditor)
		existing := env.CreateFile(folderA, owner, "editor-target.txt", []byte("hello"))

		if got := upload(folderA.ID, "editor-upload.txt", []byte("payload"), token); got.Code != http.StatusCreated {
			t.Fatalf("upload: expected 201, got %d: %s", got.Code, got.Body.String())
		}

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/files/"+existing.ID.String(),
			map[string]any{"name": "editor-renamed.txt"}, token), http.StatusOK)

		renamed, err := env.FileRepo.GetByID(ctx, existing.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if renamed == nil || renamed.Name != "editor-renamed.txt" {
			t.Fatalf("rename did not persist: %+v", renamed)
		}

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/files/"+existing.ID.String(),
			nil, token), http.StatusNoContent)

		gone, err := env.FileRepo.GetByID(ctx, existing.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if gone != nil {
			t.Error("delete did not remove the file")
		}
	})

	t.Run("a grant on one folder does not authorise a sibling", func(t *testing.T) {
		token := grantee(t, "write-containment@test.com", model.RoleEditor)

		// Same project, same grantee, a folder the grant does not cover.
		// Nothing about holding editor on /a may be usable in /b.
		outside := env.CreateFile(folderB, owner, "not-yours.txt", []byte("hello"))

		if got := upload(folderB.ID, "escape.txt", []byte("x"), token); got.Code != http.StatusForbidden {
			t.Errorf("upload into sibling: expected 403, got %d: %s", got.Code, got.Body.String())
		}

		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/shared/folders/"+folderB.ID.String()+"/folders",
			map[string]any{"name": "escape"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodPatch, "/api/v1/shared/files/"+outside.ID.String(),
			map[string]any{"name": "escape.txt"}, token), http.StatusForbidden)

		env.AssertStatus(env.Request(http.MethodDelete, "/api/v1/shared/files/"+outside.ID.String(),
			nil, token), http.StatusForbidden)

		// And it really is still there.
		if still, err := env.FileRepo.GetByID(ctx, outside.ID); err != nil {
			t.Fatalf("failed to reload file: %v", err)
		} else if still == nil {
			t.Error("a grant on /a deleted a file in /b")
		}

		// A grant deeper than the target is no help either: holding /a does
		// not mean holding the folder /a sits in.
		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/shared/folders/"+root.ID.String()+"/folders",
			map[string]any{"name": "escape-up"}, token), http.StatusForbidden)
	})

	t.Run("quota is enforced on the shared upload path", func(t *testing.T) {
		quotaProject := env.CreateProject(owner, "Quota Project", "shared-writes-quota")
		quotaRoot := env.GetRootFolder(quotaProject)
		quotaFolder := env.CreateFolder(quotaProject, owner, "drop", &quotaRoot.ID)

		user := env.CreateUser("write-quota-grantee@test.com", "Quota Grantee", false)
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    quotaProject.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   quotaFolder.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    user.ID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		token := env.GetToken(user)

		quota := int64(64)
		quotaProject.StorageQuotaBytes = &quota
		if err := env.ProjectRepo.Update(ctx, quotaProject); err != nil {
			t.Fatalf("failed to set quota: %v", err)
		}

		if got := upload(quotaFolder.ID, "small.txt", bytes.Repeat([]byte("a"), 32), token); got.Code != http.StatusCreated {
			t.Fatalf("upload within quota: expected 201, got %d: %s", got.Code, got.Body.String())
		}

		got := upload(quotaFolder.ID, "large.txt", bytes.Repeat([]byte("a"), 64), token)
		if got.Code != http.StatusInsufficientStorage {
			t.Fatalf("upload past quota: expected 507, got %d: %s", got.Code, got.Body.String())
		}

		// The rejected upload must not have left a row behind.
		files, err := env.FileRepo.ListByFolder(ctx, quotaFolder.ID)
		if err != nil {
			t.Fatalf("failed to list folder: %v", err)
		}
		for _, f := range files {
			if f.Name == "large.txt" {
				t.Error("a file rejected for quota was recorded anyway")
			}
		}
	})
}

// TestUploaderRoleIsGrantOnly checks the two places a role arrives from a
// request. The tiers are context-dependent: 'uploader' means something over a
// shared folder and nothing over a whole project, and a caller must not be
// able to talk one endpoint into the other's vocabulary.
func TestUploaderRoleIsGrantOnly(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("tier-owner@test.com", "Owner", true)
	other := env.CreateUser("tier-other@test.com", "Other", false)
	project := env.CreateProject(owner, "Tiers", "tiers")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "shared", &root.ID)

	token := env.GetToken(owner)

	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/shares", map[string]any{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "uploader",
		"subjects":      []map[string]string{{"type": "user", "id": other.ID.String()}},
	}, token), http.StatusCreated)

	// The same word as project membership: rejected.
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/members", map[string]any{
		"email": other.Email,
		"role":  "uploader",
	}, token), http.StatusBadRequest)

	// Admin is a project tier, and a grant may not delegate it.
	env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/shares", map[string]any{
		"resource_type": "folder",
		"resource_id":   folder.ID.String(),
		"role":          "admin",
		"subjects":      []map[string]string{{"type": "user", "id": other.ID.String()}},
	}, token), http.StatusBadRequest)
}
