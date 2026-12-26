package e2e

import (
	"context"
	"testing"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestShareGrantsAreProjectScoped covers the authorization defect where
// grant resolution matched folders without constraining them to the
// project being asked about.
//
// Three distinct ways it leaked, all exercised here:
//
//  1. A grant on "/reports" in project A authorised "/reports" in project B,
//     because only the path was compared.
//  2. A grant on the *root* folder of any project authorised every path in
//     every project, because the query short-circuited on `fo.path = '/'`.
//  3. Prefix matching interpolated the folder path into a LIKE pattern
//     unescaped, so a folder named with a wildcard matched siblings it does
//     not contain.
func TestShareGrantsAreProjectScoped(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("scope-owner@test.com", "Owner", true)
	outsider := env.CreateUser("scope-outsider@test.com", "Outsider", false)
	principal := authorization.PrincipalFromUser(outsider)

	// Two projects with an identically-named folder in each.
	projectA := env.CreateProject(owner, "Project A", "scope-a")
	projectB := env.CreateProject(owner, "Project B", "scope-b")

	rootA := env.GetRootFolder(projectA)
	rootB := env.GetRootFolder(projectB)

	reportsA := env.CreateFolder(projectA, owner, "reports", &rootA.ID)
	reportsB := env.CreateFolder(projectB, owner, "reports", &rootB.ID)

	if reportsA.Path != reportsB.Path {
		t.Fatalf("test needs identical paths in both projects, got %q and %q", reportsA.Path, reportsB.Path)
	}

	t.Run("a grant does not reach a same-named path in another project", func(t *testing.T) {
		grant := &model.ShareGrant{
			ProjectID:    projectA.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   reportsA.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    outsider.ID,
			Role:         model.RoleViewer,
			CreatedBy:    owner.ID,
		}
		if err := env.CreateShareGrant(ctx, grant); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		t.Cleanup(func() { _ = env.ShareGrantRepo.Delete(ctx, grant.ID, nil) })

		// The project it was granted in: allowed.
		if _, err := env.Authorizer.ReadSharedFolder(ctx, principal, authorization.FolderResource(projectA.ID, reportsA.ID)); err != nil {
			t.Error("grant should authorise its own project's folder")
		}

		// The other project, same path: denied.
		if _, err := env.Authorizer.ReadSharedFolder(ctx, principal, authorization.FolderResource(projectB.ID, reportsB.ID)); !authorization.IsDenied(err) {
			t.Error("a grant in project A must not authorise the same path in project B")
		}
	})

	t.Run("a root grant does not reach other projects", func(t *testing.T) {
		grant := &model.ShareGrant{
			ProjectID:    projectA.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   rootA.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    outsider.ID,
			Role:         model.RoleViewer,
			CreatedBy:    owner.ID,
		}
		if err := env.CreateShareGrant(ctx, grant); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		t.Cleanup(func() { _ = env.ShareGrantRepo.Delete(ctx, grant.ID, nil) })

		// A root grant covers everything within its own project.
		if _, err := env.Authorizer.ReadSharedFolder(ctx, principal, authorization.FolderResource(projectA.ID, reportsA.ID)); err != nil {
			t.Error("a root grant should cover paths inside its own project")
		}

		// It must not spill into any other project.
		if _, err := env.Authorizer.ReadSharedFolder(ctx, principal, authorization.FolderResource(projectB.ID, reportsB.ID)); !authorization.IsDenied(err) {
			t.Error("a root grant in project A must not authorise project B")
		}
	})

	t.Run("wildcards in a folder name do not widen the prefix match", func(t *testing.T) {
		// "%" is a LIKE wildcard. Unescaped, a grant on "/100%" would match
		// any sibling path, since the pattern becomes "/100%/%".
		wild := env.CreateFolder(projectA, owner, "100%", &rootA.ID)
		sibling := env.CreateFolder(projectA, owner, "100-percent-elsewhere", &rootA.ID)
		child := env.CreateFolder(projectA, owner, "inner", &sibling.ID)

		grant := &model.ShareGrant{
			ProjectID:    projectA.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   wild.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    outsider.ID,
			Role:         model.RoleViewer,
			CreatedBy:    owner.ID,
		}
		if err := env.CreateShareGrant(ctx, grant); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		t.Cleanup(func() { _ = env.ShareGrantRepo.Delete(ctx, grant.ID, nil) })

		if _, err := env.Authorizer.ReadSharedFolder(ctx, principal, authorization.FolderResource(projectA.ID, child.ID)); !authorization.IsDenied(err) {
			t.Errorf("a grant on %q must not authorise %q", wild.Path, child.Path)
		}
	})

	t.Run("a file grant does not reach another project", func(t *testing.T) {
		fileA := env.CreateFile(reportsA, owner, "q1.txt", []byte("a"))

		grant := &model.ShareGrant{
			ProjectID:    projectA.ID,
			ResourceType: model.ResourceTypeFile,
			ResourceID:   fileA.ID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    outsider.ID,
			Role:         model.RoleViewer,
			CreatedBy:    owner.ID,
		}
		if err := env.CreateShareGrant(ctx, grant); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
		t.Cleanup(func() { _ = env.ShareGrantRepo.Delete(ctx, grant.ID, nil) })

		if _, err := env.Authorizer.RequireShared(ctx, principal, authorization.FileResource(projectA.ID, fileA.ID), authorization.ActionFileRead); err != nil {
			t.Error("grant should authorise the file in its own project")
		}

		// Same file id, asked for under the wrong project.
		if _, err := env.Authorizer.RequireShared(ctx, principal, authorization.FileResource(projectB.ID, fileA.ID), authorization.ActionFileRead); !authorization.IsDenied(err) {
			t.Error("a file grant must not resolve under a different project")
		}
	})
}
