package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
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
	FileCheck   FileMutationCheck
	FolderCheck FolderMutationCheck
}

func entryPath(parentPath, name string) string {
	return strings.TrimSuffix(parentPath, "/") + "/" + name
}

func (m EntryMove) replace(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) error {
	target := m.Replacement
	if target == nil {
		return nil
	}

	q := sqlc.New(tx)
	access := newTxAccessTx(tx)
	if target.IsFolder {
		row, err := q.GetFolderForMutationForUpdate(ctx, sqlc.GetFolderForMutationForUpdateParams{ID: target.ID, ProjectID: projectID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMovePathChanged
		}
		if err != nil {
			return fmt.Errorf("failed to lock replacement folder: %w", err)
		}
		parentID := database.NullableToUUIDPtr(row.ParentID)
		if parentID == nil || *parentID != m.ParentID || row.Name != m.Name || row.Path != entryPath(m.ParentPath, m.Name) {
			return ErrMovePathChanged
		}
		if strings.HasPrefix(m.SourcePath, row.Path+"/") {
			return ErrFolderMoveCycle
		}
		if target.FolderCheck != nil {
			snapshot := FolderSnapshot{ID: target.ID, ProjectID: projectID, ParentID: parentID, Path: row.Path}
			if err := target.FolderCheck(ctx, snapshot, access); err != nil {
				return err
			}
		}
		return trashFolderSubtreeTx(ctx, q, target.ID, target.DeletedBy)
	}

	row, err := q.GetFileForMutationForUpdate(ctx, target.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrMovePathChanged
	}
	if err != nil {
		return fmt.Errorf("failed to lock replacement file: %w", err)
	}
	if row.FolderID != m.ParentID || row.Name != m.Name {
		return ErrMovePathChanged
	}
	if target.FileCheck != nil {
		snapshot := FileSnapshot{ID: target.ID, ProjectID: projectID, FolderID: row.FolderID}
		if err := target.FileCheck(ctx, snapshot, access); err != nil {
			return err
		}
	}
	if _, err := q.TrashFile(ctx, sqlc.TrashFileParams{ID: target.ID, ProjectID: projectID, DeletedBy: database.UUIDToNullable(&target.DeletedBy)}); err != nil {
		return fmt.Errorf("failed to trash replacement file: %w", err)
	}
	return nil
}
