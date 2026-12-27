package database_test

import (
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestTreeReadsHideTrashedEntries(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed tree tests")
	}
	env := testutil.NewTestEnv(t)
	ctx := t.Context()
	owner := env.CreateUser("trash-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Trash", "trash-test")
	root := env.GetRootFolder(project)
	keptFolder := env.CreateFolder(project, owner, "kept", &root.ID)
	trashFolder := env.CreateFolder(project, owner, "deleted", &root.ID)
	trashFile := env.CreateFile(root, owner, "deleted.txt", []byte("old"))
	keptFile := env.CreateFile(root, owner, "kept.txt", []byte("current"))
	child := env.CreateFile(trashFolder, owner, "child.txt", []byte("old"))

	if err := env.Tree.TrashFile(ctx, project.ID, trashFile.ID, owner.ID, testutil.AllowFileMutation, nil); err != nil {
		t.Fatal(err)
	}
	if err := env.Tree.TrashFolder(ctx, project.ID, trashFolder.ID, owner.ID, testutil.AllowFolderMutation, nil); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		lookup func() (*model.File, error)
	}{
		{"file by ID", func() (*model.File, error) { return env.Tree.GetFile(ctx, trashFile.ID) }},
		{"file in project", func() (*model.File, error) { return env.Tree.GetProjectFile(ctx, trashFile.ID, project.ID) }},
		{"file by name", func() (*model.File, error) { return env.Tree.GetByNameInFolder(ctx, root.ID, trashFile.Name) }},
		{"file in trashed folder", func() (*model.File, error) { return env.Tree.GetFile(ctx, child.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.lookup(); err != nil || got != nil {
				t.Errorf("read returned %+v, %v, want no file", got, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		lookup func() (*model.Folder, error)
	}{
		{"folder by ID", func() (*model.Folder, error) { return env.Tree.GetFolder(ctx, trashFolder.ID) }},
		{"folder by path", func() (*model.Folder, error) { return env.Tree.GetFolderByPath(ctx, project.ID, trashFolder.Path) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.lookup(); err != nil || got != nil {
				t.Errorf("read returned %+v, %v, want no folder", got, err)
			}
		})
	}

	files, err := env.Tree.ListByFolder(ctx, root.ID)
	if err != nil || len(files) != 1 || files[0].ID != keptFile.ID {
		t.Errorf("root files = %+v, %v, want only %s", files, err, keptFile.Name)
	}
	byPath, err := env.Tree.ListByFolderPath(ctx, project.ID, root.Path, 0)
	if err != nil || len(byPath) != 1 || byPath[0].ID != keptFile.ID {
		t.Errorf("files by root path = %+v, %v, want only %s", byPath, err, keptFile.Name)
	}
	folders, err := env.Tree.ListByParent(ctx, project.ID, &root.ID)
	if err != nil || len(folders) != 1 || folders[0].ID != keptFolder.ID {
		t.Errorf("root children = %+v, %v, want only %s", folders, err, keptFolder.Name)
	}
	tree, err := env.Tree.GetFolderTree(ctx, project.ID, &root.ID, 2)
	if err != nil || len(tree) != 1 || tree[0].ID != keptFolder.ID {
		t.Errorf("folder tree = %+v, %v, want only %s", tree, err, keptFolder.Name)
	}

	entries, err := env.Tree.ListTrash(ctx, project.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	set := make(map[uuid.UUID]bool, len(entries))
	for _, entry := range entries {
		set[entry.ID] = true
	}
	if len(set) != 2 || !set[trashFile.ID] || !set[trashFolder.ID] {
		t.Errorf("trash = %v, want the deleted file and folder", set)
	}
}
