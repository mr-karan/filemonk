package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

var ErrMovePathChanged = errors.New("source or destination changed during move")

// EntryMove pins the paths resolved by the caller. Permission checks run
// against the current source before the paths are compared.
type EntryMove struct {
	SourcePath  string
	ParentID    uuid.UUID
	ParentPath  string
	Name        string
	Replacement *MoveReplacement
}

// MoveReplacement identifies the exact entry the caller authorized replacing.
type MoveReplacement struct {
	ID          uuid.UUID
	DeletedBy   uuid.UUID
	IsFolder    bool
	FileCheck   authorization.FileMutationCheck
	FolderCheck authorization.FolderMutationCheck
}

func (m EntryMove) replace(ctx context.Context, tx *projectMutation) error {
	target := m.Replacement
	if target == nil {
		return nil
	}

	q := tx.q
	if target.IsFolder {
		row, err := tx.lockFolder(ctx, target.ID, ErrMovePathChanged)
		if err != nil {
			return err
		}
		parentID := NullableToUUIDPtr(row.ParentID)
		if parentID == nil || *parentID != m.ParentID || row.Name != m.Name || row.Path != entryPath(m.ParentPath, m.Name) {
			return ErrMovePathChanged
		}
		if isDescendantPath(m.SourcePath, row.Path) {
			return ErrFolderMoveCycle
		}
		if err := tx.checkFolder(ctx, row, target.FolderCheck); err != nil {
			return err
		}
		return trashFolderSubtreeTx(ctx, q, target.ID, target.DeletedBy)
	}

	row, err := tx.lockFile(ctx, target.ID, ErrMovePathChanged)
	if err != nil {
		return err
	}
	if row.FolderID != m.ParentID || row.Name != m.Name {
		return ErrMovePathChanged
	}
	if err := tx.checkFile(ctx, target.ID, row.FolderID, target.FileCheck); err != nil {
		return err
	}
	if _, err := q.TrashFile(ctx, sqlc.TrashFileParams{ID: target.ID, ProjectID: tx.projectID, DeletedBy: UUIDToNullable(&target.DeletedBy)}); err != nil {
		return fmt.Errorf("failed to trash replacement file: %w", err)
	}
	return nil
}

var ErrFileNameNotAllowed = errors.New("file name not allowed")

// FileChanges contains only the fields a caller intends to change.
type FileChanges struct {
	Name        *string
	FolderID    *uuid.UUID
	Metadata    model.JSONB
	ExpiresAt   *time.Time
	ClearTTL    bool
	NameAllowed func(string) bool
}

// RenameWithin changes a file's name while preserving its placement and metadata.
func (r *TreeStore) RenameFile(ctx context.Context, projectID, fileID uuid.UUID, newName string, check authorization.FileMutationCheck) (time.Time, error) {
	file, err := r.UpdateFile(ctx, projectID, fileID, FileChanges{Name: &newName}, check)
	if err != nil {
		return time.Time{}, err
	}
	return file.UpdatedAt, nil
}

func (r *TreeStore) UpdateFile(ctx context.Context, projectID, fileID uuid.UUID, changes FileChanges, check authorization.FileMutationCheck) (*model.File, error) {
	return r.updateFile(ctx, projectID, fileID, changes, check, nil)
}

func (r *TreeStore) MoveFile(ctx context.Context, projectID, fileID uuid.UUID, move EntryMove, nameAllowed func(string) bool, check authorization.FileMutationCheck) (*model.File, error) {
	return r.updateFile(ctx, projectID, fileID, FileChanges{Name: &move.Name, FolderID: &move.ParentID, NameAllowed: nameAllowed}, check, &move)
}

func (r *TreeStore) updateFile(ctx context.Context, projectID, fileID uuid.UUID, changes FileChanges, check authorization.FileMutationCheck, move *EntryMove) (*model.File, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (*model.File, error) {
		q := m.q
		current, err := m.lockFile(ctx, fileID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}

		sourceParent, err := m.lockFolder(ctx, current.FolderID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}

		if err := m.checkFile(ctx, fileID, current.FolderID, check); err != nil {
			return nil, err
		}

		if changes.FolderID != nil {
			destination, err := m.lockFolder(ctx, *changes.FolderID, ErrInvalidEntryParent)
			if err != nil {
				return nil, err
			}
			if move != nil {
				if move.SourcePath != entryPath(sourceParent.Path, current.Name) || move.ParentPath != destination.Path {
					return nil, ErrMovePathChanged
				}
				if err := move.replace(ctx, m); err != nil {
					return nil, err
				}
			}
		}

		if changes.Name != nil && *changes.Name != current.Name && changes.NameAllowed != nil && !changes.NameAllowed(*changes.Name) {
			return nil, ErrFileNameNotAllowed
		}

		metadata, err := encodeMetadata(changes.Metadata)
		if err != nil {
			return nil, err
		}
		result, err := q.UpdateFileFields(ctx, sqlc.UpdateFileFieldsParams{
			ID:        fileID,
			Name:      changes.Name,
			FolderID:  UUIDToNullable(changes.FolderID),
			Metadata:  metadata,
			ExpiresAt: TimePtrToTimestamptz(changes.ExpiresAt),
			ClearTtl:  changes.ClearTTL,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to update file: %w", err)
		}
		return fileToModel(result)
	})
}

var (
	ErrEntryNotFound      = notFoundError("entry not found")
	ErrInvalidEntryParent = notFoundError("destination folder not found")
	ErrFolderMoveCycle    = errors.New("cannot move a folder into itself or its descendant")
	ErrModifyRoot         = errors.New("cannot modify root folder")
)

// FolderChanges contains only the fields a caller intends to change.
type FolderChanges struct {
	Name           *string
	ParentID       *uuid.UUID
	DefaultTTLDays *int
	ClearTTL       bool

	setParent bool // Relocate can explicitly set a nil parent.
}

func (r *TreeStore) RelocateFolder(ctx context.Context, projectID uuid.UUID, folder *model.Folder) error {
	current, err := r.UpdateFolder(ctx, projectID, folder.ID, FolderChanges{
		Name: &folder.Name, ParentID: folder.ParentID, setParent: true,
		DefaultTTLDays: folder.DefaultTTLDays, ClearTTL: folder.DefaultTTLDays == nil,
	}, nil)
	if err != nil {
		return err
	}
	*folder = *current
	return nil
}

func (r *TreeStore) RenameFolder(ctx context.Context, projectID, folderID uuid.UUID, newName string, check authorization.FolderMutationCheck) (string, time.Time, error) {
	folder, err := r.UpdateFolder(ctx, projectID, folderID, FolderChanges{Name: &newName}, check)
	if err != nil {
		return "", time.Time{}, err
	}
	return folder.Path, folder.UpdatedAt, nil
}

func (r *TreeStore) UpdateFolder(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check authorization.FolderMutationCheck) (*model.Folder, error) {
	return r.updateFolder(ctx, projectID, folderID, changes, check, nil)
}

func (r *TreeStore) MoveFolder(ctx context.Context, projectID, folderID uuid.UUID, move EntryMove, check authorization.FolderMutationCheck) (*model.Folder, error) {
	return r.updateFolder(ctx, projectID, folderID, FolderChanges{Name: &move.Name, ParentID: &move.ParentID}, check, &move)
}

func (r *TreeStore) updateFolder(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check authorization.FolderMutationCheck, move *EntryMove) (*model.Folder, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (*model.Folder, error) {
		q := m.q
		row, err := m.lockFolder(ctx, folderID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}
		if row.Path == rootPath {
			return nil, ErrModifyRoot
		}

		folder := folderToModel(row)
		if err := m.checkFolder(ctx, row, check); err != nil {
			return nil, err
		}

		if changes.Name != nil {
			folder.Name = *changes.Name
		}
		if changes.ParentID != nil || changes.setParent {
			folder.ParentID = changes.ParentID
		}
		if changes.ClearTTL {
			folder.DefaultTTLDays = nil
		} else if changes.DefaultTTLDays != nil {
			folder.DefaultTTLDays = changes.DefaultTTLDays
		}

		newPath, err := m.derivePath(ctx, folder)
		if err != nil {
			return nil, err
		}
		if isDescendantPath(newPath, row.Path) {
			return nil, ErrFolderMoveCycle
		}

		if move != nil {
			if move.SourcePath != row.Path || entryPath(move.ParentPath, move.Name) != newPath {
				return nil, ErrMovePathChanged
			}
			if err := move.replace(ctx, m); err != nil {
				return nil, err
			}
		}

		result, err := q.UpdateFolderPath(ctx, sqlc.UpdateFolderPathParams{ID: folderID, Name: folder.Name, Path: newPath, ParentID: UUIDToNullable(folder.ParentID), DefaultTtlDays: IntPtrToInt32(folder.DefaultTTLDays), ProjectID: projectID})
		if err != nil {
			return nil, fmt.Errorf("failed to update folder: %w", err)
		}

		if newPath != row.Path {
			// Trashed descendants still follow their parent on restore.
			if err := q.UpdateDescendantFolderPaths(ctx, sqlc.UpdateDescendantFolderPathsParams{NewPath: newPath, OldPath: row.Path, ProjectID: projectID}); err != nil {
				return nil, fmt.Errorf("failed to update descendant paths: %w", err)
			}
		}

		return folderToModel(result), nil
	})
}

// derivePath computes where a folder will live, from its destination parent
// and its name. The parent is locked so it cannot move underneath us.
func (m *projectMutation) derivePath(ctx context.Context, folder *model.Folder) (string, error) {
	if folder.ParentID == nil {
		return entryPath(rootPath, folder.Name), nil
	}

	parent, err := m.lockFolder(ctx, *folder.ParentID, ErrInvalidEntryParent)
	if err != nil {
		return "", err
	}
	return entryPath(parent.Path, folder.Name), nil
}
