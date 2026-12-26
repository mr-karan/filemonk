package repository_test

import (
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestShareListingsAndEffectiveAccessUseNormalizedRoles(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed repository tests")
	}
	env := testutil.NewTestEnv(t)
	ctx := t.Context()
	owner := env.CreateUser("share-owner@example.com", "Owner", false)
	reader := env.CreateUser("share-reader@example.com", "Reader", false)
	group := env.CreateGroup(owner, "Contributors")
	env.AddGroupMember(group.ID, reader.ID)
	project := env.CreateProject(owner, "Shared", "shared-test")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "folder", &root.ID)
	file := env.CreateFile(folder, owner, "file.txt", []byte("content"))

	custom, err := env.AuthorizationRepo.CreateRole(ctx, repository.RoleDefinition{
		Scope: "share", Slug: "a-renamer", DisplayName: "A Renamer", Permissions: []string{"file.rename"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	grant := func(kind model.ResourceType, id uuid.UUID, role model.Role, subject model.ShareSubjectType, subjectID uuid.UUID) *model.ShareGrant {
		return &model.ShareGrant{
			ProjectID: project.ID, ResourceType: kind, ResourceID: id,
			SubjectType: subject, SubjectID: subjectID, Role: role, CreatedBy: owner.ID,
		}
	}
	for _, g := range []*model.ShareGrant{
		grant(model.ResourceTypeFile, file.ID, model.RoleEditor, model.ShareSubjectUser, reader.ID),
		grant(model.ResourceTypeFolder, folder.ID, model.RoleViewer, model.ShareSubjectUser, reader.ID),
		grant(model.ResourceTypeFile, file.ID, model.Role(custom.Slug), model.ShareSubjectGroup, group.ID),
		grant(model.ResourceTypeFolder, folder.ID, model.Role(custom.Slug), model.ShareSubjectGroup, group.ID),
	} {
		if err := env.CreateShareGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
	}

	files, total, err := env.ShareGrantRepo.ListSharedFiles(ctx, reader.ID, 10, 0)
	if err != nil || total != 1 || len(files) != 1 || files[0].File.ID != file.ID || files[0].Role != model.RoleEditor {
		t.Fatalf("shared files = %+v, total %d, error %v, want one file shown as editor", files, total, err)
	}
	folders, total, err := env.ShareGrantRepo.ListSharedFolders(ctx, reader.ID, 10, 0)
	if err != nil || total != 1 || len(folders) != 1 || folders[0].Folder.ID != folder.ID || folders[0].Role != model.RoleViewer {
		t.Fatalf("shared folders = %+v, total %d, error %v, want one folder shown as viewer", folders, total, err)
	}

	access, err := env.AuthorizationRepo.ResolveEffectiveAccess(ctx, reader.ID, project.ID, authorization.ResourceFile, &file.ID)
	if err != nil {
		t.Fatal(err)
	}
	if access.ShareRole != "viewer" || access.SharedRootPath != folder.Path {
		t.Errorf("effective share role = %q, root = %q, want viewer at %q", access.ShareRole, access.SharedRootPath, folder.Path)
	}
	access, err = env.AuthorizationRepo.ResolveEffectiveAccess(ctx, reader.ID, project.ID, authorization.ResourceFolder, &folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, permission := range []string{"file.download", "file.rename"} {
		if !slices.Contains(access.PermissionCodes, permission) {
			t.Errorf("effective permissions = %v, missing %q", access.PermissionCodes, permission)
		}
	}
}
