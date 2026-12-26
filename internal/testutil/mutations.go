package testutil

import (
	"context"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func AllowProjectMutation(context.Context, authorization.TxAccess) error {
	return nil
}

func AllowFolderMutation(context.Context, authorization.FolderSnapshot, authorization.TxAccess) error {
	return nil
}

func AllowFileMutation(context.Context, authorization.FileSnapshot, authorization.TxAccess) error {
	return nil
}

func (e *TestEnv) RenameFile(ctx context.Context, projectID, fileID uuid.UUID, name string, check authorization.FileMutationCheck) error {
	_, err := e.Tree.UpdateFile(ctx, projectID, fileID, repository.FileChanges{Name: &name}, check, nil)
	return err
}

func (e *TestEnv) RenameFolder(ctx context.Context, projectID, folderID uuid.UUID, name string, check authorization.FolderMutationCheck) (string, error) {
	folder, err := e.Tree.UpdateFolder(ctx, projectID, folderID, repository.FolderChanges{Name: &name}, check, nil)
	if err != nil {
		return "", err
	}
	return folder.Path, nil
}

func (e *TestEnv) RelocateFolder(ctx context.Context, projectID uuid.UUID, folder *model.Folder) error {
	current, err := e.Tree.UpdateFolder(ctx, projectID, folder.ID, repository.FolderChanges{
		Name: &folder.Name, ParentID: folder.ParentID,
		DefaultTTLDays: folder.DefaultTTLDays, ClearTTL: folder.DefaultTTLDays == nil,
	}, AllowFolderMutation, nil)
	if err != nil {
		return err
	}
	*folder = *current.Folder
	return nil
}
