package e2e

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/search"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestScopedSearchUsesPathBoundariesAndEscapes(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()
	owner := env.CreateUser("search-scope@test.com", "Owner", true)
	project := env.CreateProject(owner, "Search Scope", "search-scope")
	root := env.GetRootFolder(project)
	scopedSearch := func(query, kind string, folderID uuid.UUID) *repository.ProjectSearchResult {
		t.Helper()
		result, err := env.FileRepo.SearchProject(ctx, project.ID, search.Filters{Query: query, Kind: kind, FolderID: &folderID, Limit: 50})
		if err != nil {
			t.Fatalf("scoped %s search for %q failed: %v", kind, query, err)
		}
		return result
	}

	foo := env.CreateFolder(project, owner, "foo", &root.ID)
	foobar := env.CreateFolder(project, owner, "foobar", &root.ID)
	fooChild := env.CreateFolder(project, owner, "child", &foo.ID)
	foobarChild := env.CreateFolder(project, owner, "child", &foobar.ID)
	fooFile := env.CreateFile(foo, owner, "needle.txt", []byte("foo"))
	env.CreateFile(foobar, owner, "needle.txt", []byte("foobar"))
	fooChildFile := env.CreateFile(fooChild, owner, "needle-child.txt", []byte("foo child"))
	env.CreateFile(foobarChild, owner, "needle-child.txt", []byte("foobar child"))

	files := scopedSearch("needle", "file", foo.ID)
	if files.Total != 2 || len(files.Files) != 2 {
		t.Fatalf("scoped file search returned %d results, want 2: %+v", files.Total, files.Files)
	}
	assertFileIDs(t, files.Files, fooFile.ID, fooChildFile.ID)

	folders := scopedSearch("child", "folder", foo.ID)
	if folders.Total != 1 || len(folders.Folders) != 1 || folders.Folders[0].ID != fooChild.ID {
		t.Fatalf("scoped folder search returned total=%d folders=%+v, want foo child only", folders.Total, folders.Folders)
	}

	for _, tc := range []struct {
		name    string
		sibling string
	}{
		{name: "100%", sibling: "100-percent-elsewhere"},
		{name: "note_1", sibling: "noteX1"},
	} {
		scoped := env.CreateFolder(project, owner, tc.name, &root.ID)
		other := env.CreateFolder(project, owner, tc.sibling, &root.ID)
		scopedChild := env.CreateFolder(project, owner, "inside", &scoped.ID)
		otherChild := env.CreateFolder(project, owner, "inside", &other.ID)
		scopedFile := env.CreateFile(scopedChild, owner, "literal-match.txt", []byte("scoped"))
		env.CreateFile(otherChild, owner, "literal-match.txt", []byte("sibling"))

		files := scopedSearch("literal-match", "file", scoped.ID)
		if files.Total != 1 || len(files.Files) != 1 || files.Files[0].ID != scopedFile.ID {
			t.Fatalf("file search under %q returned total=%d files=%+v, want scoped file only", tc.name, files.Total, files.Files)
		}

		folders := scopedSearch("inside", "folder", scoped.ID)
		if folders.Total != 1 || len(folders.Folders) != 1 || folders.Folders[0].ID != scopedChild.ID {
			t.Fatalf("folder search under %q returned total=%d folders=%+v, want scoped folder only", tc.name, folders.Total, folders.Folders)
		}
	}
}

func assertFileIDs(t *testing.T, files []*model.File, want ...uuid.UUID) {
	t.Helper()
	got := make(map[uuid.UUID]bool, len(files))
	for _, file := range files {
		got[file.ID] = true
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("search results do not contain file %s", id)
		}
	}
	if len(got) != len(want) {
		t.Errorf("search returned unexpected file IDs: %v", got)
	}
}
