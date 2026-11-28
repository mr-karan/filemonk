package e2e

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestCreateDoesNotBuildOnAPathThatIsMoving covers the half of the folder tree
// the relocation lock did not cover.
//
// Relocation serializes against other relocations, but creation derived its
// path from a plain read outside any transaction and then inserted. A rename of
// /a to /b committing in between left the new folder with parent_id pointing at
// /b and a path under /a — a folder in one place according to its parentage and
// in another according to its path.
//
// That is not cosmetic. Share containment is decided by path prefixes: the new
// folder stays inside a share of /a it was never in, and falls outside the
// share of /b it now belongs to.
func TestCreateDoesNotBuildOnAPathThatIsMoving(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("createrace@test.com", "Owner", true)
	project := env.CreateProject(owner, "Create Race", "create-race")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "a", &root.ID)

	// A relocation of the parent, frozen halfway: the new path is written but
	// not yet committed, so a reader outside the transaction still sees /a.
	tx, err := env.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("failed to begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`UPDATE folders SET name = 'b', path = '/b' WHERE id = $1`, parent.ID,
	); err != nil {
		t.Fatalf("failed to start the rename: %v", err)
	}

	child := &model.Folder{
		ID:        repository.NewUUID(),
		ProjectID: project.ID,
		ParentID:  &parent.ID,
		Name:      "child",
		CreatedBy: owner.ID,
	}

	created := make(chan error, 1)
	go func() { created <- env.FolderRepo.Create(ctx, child) }()

	// Long enough for the create to have read the parent — the whole point is
	// that what it read must not be allowed to go stale.
	time.Sleep(300 * time.Millisecond)

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("failed to commit the rename: %v", err)
	}

	select {
	case err := <-created:
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("create never returned")
	}

	var childPath, parentPath string
	if err := env.DB.Pool.QueryRow(ctx, `
		SELECT c.path, p.path
		FROM folders c JOIN folders p ON p.id = c.parent_id
		WHERE c.id = $1`, child.ID,
	).Scan(&childPath, &parentPath); err != nil {
		t.Fatalf("failed to read the new folder: %v", err)
	}

	want := parentPath + "/" + child.Name
	if childPath != want {
		t.Errorf("the new folder sits at %q but its parent is at %q (want %q) — "+
			"it is inside a share of the parent's old subtree and outside a share "+
			"of the one it actually belongs to", childPath, parentPath, want)
	}
}

func TestGetRootFolderConcurrentCreation(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("root-race@test.com", "Owner", true)
	project := env.CreateProject(owner, "Root Race", "root-race")

	// A project created before atomic owner setup can lack a root folder.
	if _, err := env.DB.Pool.Exec(ctx, `DELETE FROM folders WHERE project_id = $1 AND path = '/'`, project.ID); err != nil {
		t.Fatalf("failed to remove the project's root folder: %v", err)
	}

	const callers = 8
	start := make(chan struct{})
	type result struct {
		folder *model.Folder
		err    error
	}
	results := make(chan result, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			folder, err := env.FolderRepo.GetRootFolder(ctx, project.ID, owner.ID)
			results <- result{folder: folder, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var rootID = uuid.Nil
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent root lookup failed: %v", result.err)
		}
		if result.folder == nil {
			t.Fatal("concurrent root lookup returned nil folder")
		}
		if rootID == uuid.Nil {
			rootID = result.folder.ID
		} else if result.folder.ID != rootID {
			t.Fatalf("concurrent root lookups returned different folders: %s and %s", rootID, result.folder.ID)
		}
	}

	var count int
	if err := env.DB.Pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM folders WHERE project_id = $1 AND parent_id IS NULL AND name = '' AND deleted_at IS NULL`, project.ID,
	).Scan(&count); err != nil {
		t.Fatalf("failed to count root folders: %v", err)
	}
	if count != 1 {
		t.Fatalf("live root folder count = %d, want 1", count)
	}
}
