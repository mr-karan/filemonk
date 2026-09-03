package e2e

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestConcurrentRelocatesKeepTheTreeConsistent checks the invariant that makes
// paths usable at all: every folder's path is its parent's path plus its name.
//
// Paths are denormalised — they exist so that "everything under this folder"
// is one indexed prefix query instead of a recursive walk — and a rename has
// to rewrite every descendant to keep them true. Two renames touching the same
// branch at once are where that goes wrong: rename an ancestor while a child is
// being moved and the child can be rewritten from a path its parent has already
// left, stranding a whole subtree at an address nothing points to.
//
// Share containment is decided by these prefixes, so a stranded subtree is not
// only a display problem: a folder can end up matching a share it was moved out
// of.
//
// This does not assert a particular interleaving — it asserts that no
// interleaving leaves the tree describing something that is not a tree.
func TestConcurrentRelocatesKeepTheTreeConsistent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("race@test.com", "Owner", true)
	project := env.CreateProject(owner, "Race", "race")
	root := env.GetRootFolder(project)

	// A branch deep enough that an ancestor rename has descendants to rewrite,
	// and wide enough that two renames can pick different levels of the same
	// branch.
	top := env.CreateFolder(project, owner, "top", &root.ID)
	mid := env.CreateFolder(project, owner, "mid", &top.ID)
	leaf := env.CreateFolder(project, owner, "leaf", &mid.ID)
	sibling := env.CreateFolder(project, owner, "sibling", &top.ID)
	env.CreateFolder(project, owner, "deep", &leaf.ID)

	const rounds = 25

	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup

		// Rename the ancestor and the middle of the same branch at once. Both
		// rewrites cover the leaf.
		for i, target := range []struct {
			id   string
			name string
		}{
			{"top", "top"},
			{"mid", "mid"},
			{"sibling", "sibling"},
		} {
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()

				var folderID = map[string]interface{}{}
				_ = folderID

				var id = top.ID
				switch name {
				case "mid":
					id = mid.ID
				case "sibling":
					id = sibling.ID
				}

				current, err := env.FolderRepo.GetByID(ctx, id)
				if err != nil || current == nil {
					return
				}

				current.Name = name + "-" + string(rune('a'+round))
				if err := env.FolderRepo.Relocate(ctx, project.ID, current); err != nil {
					// A relocate that loses a race may legitimately fail — but
					// not with a deadlock. Renames serialize per project
					// precisely so that a user never sees one.
					if strings.Contains(err.Error(), "deadlock") {
						t.Errorf("relocate %s deadlocked: %v", name, err)
					}
				}
			}(i, target.name)
		}

		wg.Wait()
	}

	// Every folder is now checked against its parent. A path that disagrees
	// means some rewrite ran against a parent path that had already moved.
	rows, err := env.DB.Pool.Query(ctx, `
		SELECT c.path, c.name, p.path
		FROM folders c
		JOIN folders p ON p.id = c.parent_id
		WHERE c.project_id = $1`, project.ID)
	if err != nil {
		t.Fatalf("failed to read folders: %v", err)
	}
	defer rows.Close()

	checked := 0
	for rows.Next() {
		var childPath, childName, parentPath string
		if err := rows.Scan(&childPath, &childName, &parentPath); err != nil {
			t.Fatalf("failed to scan folder: %v", err)
		}

		want := parentPath + "/" + childName
		if parentPath == "/" {
			want = "/" + childName
		}

		if childPath != want {
			t.Errorf("folder %q sits at %q but its parent is at %q — the subtree is "+
				"stranded at a path nothing points to", childName, childPath, parentPath)
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed to read folders: %v", err)
	}

	if checked < 4 {
		t.Fatalf("only %d folders checked; the test is not exercising the tree", checked)
	}

	// And no folder is left under a path that no longer has a folder of its
	// own — the other way a rewrite can go wrong is to leave an orphan prefix.
	var orphans int
	if err := env.DB.Pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM folders c
		WHERE c.project_id = $1
		  AND c.parent_id IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1 FROM folders p
			WHERE p.id = c.parent_id AND c.path LIKE p.path || '%'
		  )`, project.ID).Scan(&orphans); err != nil {
		t.Fatalf("failed to check for orphans: %v", err)
	}
	if orphans > 0 {
		t.Errorf("%d folders sit outside their parent's subtree", orphans)
	}

	// Sanity: the assertions above are only meaningful if the renames actually
	// happened.
	final, err := env.FolderRepo.GetByID(ctx, leaf.ID)
	if err != nil || final == nil {
		t.Fatalf("failed to re-read leaf: %v", err)
	}
	if !strings.HasSuffix(final.Path, "/leaf") {
		t.Errorf("leaf path %q lost its own name", final.Path)
	}
}
