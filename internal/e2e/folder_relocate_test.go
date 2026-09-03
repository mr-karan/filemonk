package e2e

import (
	"context"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestFolderRelocate covers two defects in rename and move:
//
//  1. The folder row and its descendants' paths were updated by two separate
//     calls, so a failure between them left an inconsistent tree.
//  2. The update never wrote parent_id, so a move changed the path while
//     leaving the folder linked to its previous parent — path and parentage
//     disagreed about where the folder lived.
//  3. The new path was supplied by the caller, and the HTTP handler never
//     computed one — so a rename through the API silently skipped the
//     descendant rewrite. Relocate derives the path itself now, and these
//     tests pass only a name or a parent, never a path.
func TestFolderRelocate(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("relocate@test.com", "Owner", true)
	project := env.CreateProject(owner, "Relocate", "relocate")
	root := env.GetRootFolder(project)

	t.Run("renaming rewrites descendant paths", func(t *testing.T) {
		parent := env.CreateFolder(project, owner, "before", &root.ID)
		child := env.CreateFolder(project, owner, "child", &parent.ID)
		grandchild := env.CreateFolder(project, owner, "grandchild", &child.ID)

		// Only the name changes. The path is derived inside Relocate — a test
		// that assigns it by hand cannot detect a caller that never computes
		// one, which is how this bug survived its first test.
		parent.Name = "after"

		if err := env.FolderRepo.Relocate(ctx, project.ID, parent); err != nil {
			t.Fatalf("relocate failed: %v", err)
		}

		gotChild, err := env.FolderRepo.GetByID(ctx, child.ID)
		if err != nil {
			t.Fatalf("failed to read child: %v", err)
		}
		if gotChild.Path != "/after/child" {
			t.Errorf("child path = %q, want %q", gotChild.Path, "/after/child")
		}

		gotGrandchild, err := env.FolderRepo.GetByID(ctx, grandchild.ID)
		if err != nil {
			t.Fatalf("failed to read grandchild: %v", err)
		}
		if gotGrandchild.Path != "/after/child/grandchild" {
			t.Errorf("grandchild path = %q, want %q", gotGrandchild.Path, "/after/child/grandchild")
		}
	})

	t.Run("moving reparents the folder, not just its path", func(t *testing.T) {
		source := env.CreateFolder(project, owner, "source", &root.ID)
		target := env.CreateFolder(project, owner, "target", &root.ID)
		moving := env.CreateFolder(project, owner, "moving", &source.ID)

		moving.ParentID = &target.ID

		if err := env.FolderRepo.Relocate(ctx, project.ID, moving); err != nil {
			t.Fatalf("relocate failed: %v", err)
		}

		got, err := env.FolderRepo.GetByID(ctx, moving.ID)
		if err != nil {
			t.Fatalf("failed to read moved folder: %v", err)
		}

		if got.Path != "/target/moving" {
			t.Errorf("path = %q, want %q", got.Path, "/target/moving")
		}

		// The regression: the path moved but parent_id did not, so the folder
		// still appeared under its old parent when listing by parent.
		if got.ParentID == nil || *got.ParentID != target.ID {
			t.Errorf("parent = %v, want %v — a move must reparent, not just repath", got.ParentID, target.ID)
		}

		children, err := env.FolderRepo.ListByParent(ctx, project.ID, &target.ID)
		if err != nil {
			t.Fatalf("failed to list target children: %v", err)
		}
		if len(children) != 1 || children[0].ID != moving.ID {
			t.Errorf("target should contain the moved folder, got %d children", len(children))
		}
	})

	t.Run("a name containing a wildcard does not drag in siblings", func(t *testing.T) {
		wild := env.CreateFolder(project, owner, "note_1", &root.ID)
		sibling := env.CreateFolder(project, owner, "noteX1", &root.ID)
		siblingChild := env.CreateFolder(project, owner, "inner", &sibling.ID)

		wild.Name = "renamed"

		if err := env.FolderRepo.Relocate(ctx, project.ID, wild); err != nil {
			t.Fatalf("relocate failed: %v", err)
		}

		// "_" is a LIKE wildcard: unescaped, renaming /note_1 rewrote the
		// paths beneath /noteX1 too.
		got, err := env.FolderRepo.GetByID(ctx, siblingChild.ID)
		if err != nil {
			t.Fatalf("failed to read sibling child: %v", err)
		}
		if got.Path != "/noteX1/inner" {
			t.Errorf("sibling child path = %q, want %q — renaming a folder must not touch siblings", got.Path, "/noteX1/inner")
		}
	})
}
