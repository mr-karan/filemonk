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
		if m.SourcePath != row.Path && PathWithin(m.SourcePath, row.Path) {
			return ErrFolderMoveCycle
		}
		if err := tx.checkFolder(ctx, row, target.FolderCheck); err != nil {
			return err
		}
		tx.trashedFolder(row.ID, row.Path)
		return trashFolderSubtreeTx(ctx, q, target.ID, target.DeletedBy)
	}

	row, err := tx.lockFile(ctx, target.ID, ErrMovePathChanged)
	if err != nil {
		return err
	}
	if row.FolderID != m.ParentID || row.Name != m.Name {
		return ErrMovePathChanged
	}
	if err := tx.checkFile(ctx, row, m.ParentPath, target.FileCheck); err != nil {
		return err
	}
	if _, err := q.TrashFile(ctx, sqlc.TrashFileParams{ID: target.ID, ProjectID: tx.projectID, DeletedBy: UUIDToNullable(&target.DeletedBy)}); err != nil {
		return fmt.Errorf("failed to trash replacement file: %w", err)
	}
	file, err := fileToModel(row)
	if err != nil {
		return err
	}
	tx.trashedFile(file, m.ParentPath)
	return nil
}

var ErrFileNameNotAllowed = errors.New("file name not allowed")

type FileChanges struct {
	Name     *string
	FolderID *uuid.UUID
	// FolderPath makes the move fail if the folder is no longer there.
	FolderPath  string
	Metadata    model.JSONB
	TTLDays     *int
	ExpiresAt   *time.Time
	ClearTTL    bool
	NameAllowed func(string) bool
}

type FileChangeResult struct {
	*model.File
	SourceName            string
	SourcePath            string
	DestinationFolderPath string
}

func (r *TreeStore) UpdateFile(ctx context.Context, projectID, fileID uuid.UUID, changes FileChanges, check authorization.FileMutationCheck, audit AuditEvent[*FileChangeResult]) (*FileChangeResult, error) {
	return r.updateFile(ctx, projectID, fileID, changes, check, nil, audit)
}

func (r *TreeStore) MoveFile(ctx context.Context, projectID, fileID uuid.UUID, move EntryMove, nameAllowed func(string) bool, check authorization.FileMutationCheck, audit AuditEvent[*FileChangeResult]) (*FileChangeResult, error) {
	return r.updateFile(ctx, projectID, fileID, FileChanges{Name: &move.Name, FolderID: &move.ParentID, NameAllowed: nameAllowed}, check, &move, audit)
}

func (r *TreeStore) updateFile(ctx context.Context, projectID, fileID uuid.UUID, changes FileChanges, check authorization.FileMutationCheck, move *EntryMove, audit AuditEvent[*FileChangeResult]) (*FileChangeResult, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (*FileChangeResult, error) {
		q := m.q
		current, err := m.lockFile(ctx, fileID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}

		sourceParent, err := m.lockFolder(ctx, current.FolderID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}

		if err := m.checkFile(ctx, current, sourceParent.Path, check); err != nil {
			return nil, err
		}

		destinationPath := sourceParent.Path
		if changes.FolderID != nil {
			destination, err := m.lockFolder(ctx, *changes.FolderID, ErrInvalidEntryParent)
			if err != nil {
				return nil, err
			}
			destinationPath = destination.Path
			if changes.FolderPath != "" && changes.FolderPath != destination.Path {
				return nil, ErrMovePathChanged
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
		file, err := fileToModel(result)
		if err != nil {
			return nil, err
		}
		change := &FileChangeResult{
			File: file, SourceName: current.Name,
			SourcePath: entryPath(sourceParent.Path, current.Name), DestinationFolderPath: destinationPath,
		}
		return change, recordChange(ctx, r, m, audit, change)
	})
}

var (
	ErrEntryNotFound      = errors.New("entry not found")
	ErrInvalidEntryParent = errors.New("destination folder not found")
	ErrFolderMoveCycle    = errors.New("cannot move a folder into itself or its descendant")
	ErrModifyRoot         = errors.New("cannot modify root folder")
)

type FolderChanges struct {
	Name     *string
	ParentID *uuid.UUID
	// ParentPath makes the move fail if the parent is no longer there.
	ParentPath     string
	DefaultTTLDays *int
	ClearTTL       bool
}

type FolderChangeResult struct {
	*model.Folder
	SourcePath string
}

func (r *TreeStore) UpdateFolder(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check authorization.FolderMutationCheck, audit AuditEvent[*FolderChangeResult]) (*FolderChangeResult, error) {
	return r.updateFolder(ctx, projectID, folderID, changes, check, nil, audit)
}

func (r *TreeStore) MoveFolder(ctx context.Context, projectID, folderID uuid.UUID, move EntryMove, check authorization.FolderMutationCheck, audit AuditEvent[*FolderChangeResult]) (*FolderChangeResult, error) {
	return r.updateFolder(ctx, projectID, folderID, FolderChanges{Name: &move.Name, ParentID: &move.ParentID}, check, &move, audit)
}

func (r *TreeStore) updateFolder(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check authorization.FolderMutationCheck, move *EntryMove, audit AuditEvent[*FolderChangeResult]) (*FolderChangeResult, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (*FolderChangeResult, error) {
		q := m.q
		row, err := m.lockMutableFolder(ctx, folderID, ErrEntryNotFound)
		if err != nil {
			return nil, err
		}

		folder := folderToModel(row)
		if err := m.checkFolder(ctx, row, check); err != nil {
			return nil, err
		}

		if changes.Name != nil {
			folder.Name = *changes.Name
		}
		if changes.ParentID != nil {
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
		if changes.ParentPath != "" && entryPath(changes.ParentPath, folder.Name) != newPath {
			return nil, ErrMovePathChanged
		}
		if newPath != row.Path && PathWithin(newPath, row.Path) {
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
			if err := q.UpdateDescendantFolderPaths(ctx, sqlc.UpdateDescendantFolderPathsParams{NewPath: newPath, FolderID: folderID}); err != nil {
				return nil, fmt.Errorf("failed to update descendant paths: %w", err)
			}
		}

		change := &FolderChangeResult{Folder: folderToModel(result), SourcePath: row.Path}
		return change, recordChange(ctx, r, m, audit, change)
	})
}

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
