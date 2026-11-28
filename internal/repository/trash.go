package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// ErrTrashEntryNotFound means the id names nothing in this project's trash.
var ErrTrashEntryNotFound = notFoundError("trash entry not found")

// ErrCannotTrashRoot means the caller tried to delete a project's root folder,
// which is a refusal rather than a fault — the handler answers 403 rather than
// reporting a server error for something the caller did.
var ErrCannotTrashRoot = errors.New("cannot trash the root folder")

// TrashEntry is one thing a user deleted, as the trash page shows it.
type TrashEntry struct {
	ID uuid.UUID `json:"id"`
	// Kind is "file" or "folder".
	Kind model.ResourceType `json:"kind"`
	Name string             `json:"name"`
	// OriginalPath is where it lived, including its own name. The parent may
	// be in the trash too, so this is the only record of where a restore
	// would have put it back.
	OriginalPath string `json:"original_path"`
	SizeBytes    int64  `json:"size_bytes"`
	// DeletedByName is nil when the account that deleted it has since been
	// removed.
	DeletedByName *string   `json:"deleted_by_name"`
	DeletedAt     time.Time `json:"deleted_at"`
}

// TrashListLimit caps how much of a project's trash one page shows. Past this
// the answer is retention, not scrolling.
//
// It lives here, with the query it bounds, because the API and the rendered
// page each had their own copy of the number and a comment saying it matched
// the other one — which is the comment you write when nothing enforces it.
const TrashListLimit = 500

// List returns what a project's trash holds, newest first.
func (r *TreeStore) ListTrash(ctx context.Context, projectID uuid.UUID, limit int) ([]*TrashEntry, error) {
	rows, err := r.db.Queries.ListTrashRoots(ctx, sqlc.ListTrashRootsParams{ProjectID: projectID, Limit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("failed to list trash: %w", err)
	}
	var entries []*TrashEntry
	for _, row := range rows {
		entries = append(entries, trashEntryToModel(sqlc.GetTrashEntryRow(row)))
	}
	return entries, nil
}

// Get resolves one id in a project's trash, telling the caller which table it
// came from. Returns ErrTrashEntryNotFound when the id names nothing trashed
// here — including when it names a live row, which a restore must not touch.
func (r *TreeStore) GetTrashEntry(ctx context.Context, projectID, id uuid.UUID) (*TrashEntry, error) {
	row, err := r.db.Queries.GetTrashEntry(ctx, sqlc.GetTrashEntryParams{ProjectID: projectID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to get trash entry: %w", err)
	}

	return trashEntryToModel(row), nil
}

func trashEntryToModel(row sqlc.GetTrashEntryRow) *TrashEntry {
	return &TrashEntry{Kind: model.ResourceType(row.Kind), ID: row.ID, Name: row.Name, OriginalPath: row.OriginalPath, SizeBytes: row.SizeBytes, DeletedByName: row.DeletedByName, DeletedAt: TimestamptzToTime(row.DeletedAt)}
}

// TrashFile stamps one file. The object it points at is left alone: that is
// the whole point, and purge is the only thing that touches storage.
func (r *TreeStore) TrashFile(ctx context.Context, projectID, fileID, userID uuid.UUID, check authorization.FileMutationCheck) error {
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		if check != nil {
			if err := m.lockFileInProject(ctx, fileID, check, ErrTrashEntryNotFound); err != nil {
				return err
			}
		}
		tag, err := m.q.TrashFile(ctx, sqlc.TrashFileParams{ID: fileID, ProjectID: projectID, DeletedBy: UUIDToNullable(&userID)})
		if err != nil {
			return fmt.Errorf("failed to trash file: %w", err)
		}
		if tag == 0 {
			return ErrTrashEntryNotFound
		}
		return nil
	})
}

// checkRestoreFitsQuota refuses a restore that would put the project over its
// storage quota.
//
// Trashed rows do not count toward the quota — that is what makes deleting free
// up space. The consequence is that restoring re-admits bytes the quota is not
// currently accounting for, and without this a member at their limit could
// delete, refill, restore, and hold twice their allowance, repeatably.
//
// Refusing is the honest reading: the trash is an undo, not a second allowance.
// It does mean someone who deleted files to get under quota cannot simply
// change their mind, and the error says so rather than reporting a generic
// failure. Same lock and same resolution as an upload, because a quota decided
// from a figure read before the lock guarantees nothing.
func (m *projectMutation) checkRestoreFitsQuota(ctx context.Context, incoming int64) error {
	if incoming <= 0 {
		return nil
	}
	return m.checkQuota(ctx, incoming)
}

// TrashExpired moves files whose TTL has passed into the trash, and reports how
// many it moved.
//
// Expiry used to destroy the row and the object outright, which made it the one
// deletion in the system that was not recoverable — a file someone deleted got
// the retention window, a file that reached its TTL got nothing, and neither
// the trash page nor anything else admitted the difference. Now the two agree:
// expiry is a deletion like any other, and purgeExpiredTrash is the only thing
// that destroys bytes.
//
// The windows stack deliberately. A 7-day TTL followed by a 30-day trash
// retention keeps the bytes for 37 days, because the second window is the
// undo, not part of the lifetime.
//
// deleted_by is left NULL: nobody deleted this. The trash page already renders
// a NULL as no name, because it has to handle an account that has since been
// removed.
//
// Rows already in the trash are skipped by the deleted_at IS NULL predicate, so
// a file cannot be re-stamped on the next pass and have its retention window
// restarted forever.
// One project at a time, each under that project's advisory lock and in its own
// transaction.
//
// It used to be a single UPDATE across every project, which took row locks in
// whatever order the plan produced and took the advisory lock never. That is
// one half of a cycle: a MOVE-overwrite holds its source row and reaches for
// its destination while the reaper, having locked the destination, reaches for
// the source. Working inside the same lock every other entry mutation takes
// removes it, and a project whose lock is busy simply waits its turn.
func (r *TreeStore) TrashExpired(ctx context.Context, limit int) (int, error) {
	projects, err := r.db.Queries.ProjectsWithExpiredFiles(ctx, int32(limit))
	if err != nil {
		return 0, fmt.Errorf("failed to find projects with expired files: %w", err)
	}

	total := 0
	for _, projectID := range projects {
		if total >= limit {
			break
		}
		trashed, err := r.trashExpiredForProject(ctx, projectID, limit-total)
		if err != nil {
			return total, err
		}
		total += trashed
	}

	return total, nil
}

func (r *TreeStore) trashExpiredForProject(ctx context.Context, projectID uuid.UUID, limit int) (int, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (int, error) {
		queries := m.q
		tag, err := queries.TrashExpiredFilesForProject(ctx, sqlc.TrashExpiredFilesForProjectParams{ProjectID: projectID, Limit: int32(limit)})
		if err != nil {
			return 0, fmt.Errorf("failed to trash expired files: %w", err)
		}

		return int(tag), nil
	})
}

// TrashFolder stamps a subtree in one transaction so it cannot change between
// the optional authorization check and the update.
func (r *TreeStore) TrashFolder(ctx context.Context, projectID, folderID, userID uuid.UUID, check authorization.FolderMutationCheck) error {
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		row, err := m.lockFolder(ctx, folderID, ErrTrashEntryNotFound)
		if err != nil {
			return err
		}
		if row.Path == rootPath {
			return ErrCannotTrashRoot
		}
		if err := m.checkFolder(ctx, row, check); err != nil {
			return err
		}
		return trashFolderSubtreeTx(ctx, m.q, folderID, userID)
	})
}

func trashFolderSubtreeTx(ctx context.Context, q *sqlc.Queries, folderID, userID uuid.UUID) error {
	// After the lock, not before: the transaction's own start time would take
	// the whole wait off the retention window these rows are owed. One value for
	// both statements, because restore matches the exact instant to find what
	// was deleted together.
	deletedAt, err := q.StatementNow(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the database clock: %w", err)
	}
	stamp := TimeToTimestamptz(deletedAt)

	if _, err := q.TrashFolderSubtree(ctx, sqlc.TrashFolderSubtreeParams{ID: folderID, DeletedBy: UUIDToNullable(&userID), DeletedAt: stamp}); err != nil {
		return fmt.Errorf("failed to trash folder subtree: %w", err)
	}

	// Rows already in the trash keep their earlier stamp, so something deleted
	// on its own last week stays its own trash entry rather than being
	// absorbed into today's delete.
	if _, err := q.TrashFolderFiles(ctx, sqlc.TrashFolderFilesParams{ID: folderID, DeletedBy: UUIDToNullable(&userID), DeletedAt: stamp}); err != nil {
		return fmt.Errorf("failed to trash folder contents: %w", err)
	}

	return nil
}

// RestoreTrashEntry puts an entry back and reports the name it came back under.
func (r *TreeStore) RestoreTrashEntry(ctx context.Context, projectID, id uuid.UUID, kind model.ResourceType, check func(context.Context, authorization.TxAccess) error) (string, error) {
	name, err := mutateProject(ctx, r.db, projectID, true, func(m *projectMutation) (string, error) {
		if check != nil {
			if err := check(ctx, &txAccess{queries: m.q}); err != nil {
				return "", err
			}
		}
		if kind == model.ResourceTypeFolder {
			return m.restoreFolder(ctx, id)
		}
		return m.restoreFile(ctx, id)
	})
	if errors.Is(err, ErrProjectNotFound) {
		return "", ErrTrashEntryNotFound
	}
	return name, err
}

func (m *projectMutation) restoreFile(ctx context.Context, fileID uuid.UUID) (string, error) {
	projectID := m.projectID
	row, err := m.q.GetTrashedFileForRestore(ctx, sqlc.GetTrashedFileForRestoreParams{ID: fileID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed file: %w", err)
	}
	name, folderID, folderDeleted, sizeBytes := row.Name, row.FolderID, row.FolderDeleted, row.SizeBytes

	if err := m.checkRestoreFitsQuota(ctx, sizeBytes); err != nil {
		return "", err
	}

	// The folder it came from may be in the trash itself, or may have been
	// purged out from under it. Landing at the project root is better than
	// refusing: the file is what the user asked for back, and they can move it
	// afterwards.
	if folderDeleted {
		root, err := getRootFolder(ctx, m.q, projectID)
		if err != nil {
			return "", err
		}
		folderID = root.ID
	}

	name, err = chooseEntryName(ctx, m.q, folderID, name, model.ResourceTypeFile, model.UploadConflictKeepBoth)
	if err != nil {
		return "", err
	}

	// A TTL that has already passed is cleared on the way out.
	//
	// Expiry now moves a file to the trash rather than destroying it, so the
	// most likely thing in there is a file that expired — and restoring it
	// without this would hand back something invisible: every read filters on
	// expires_at > NOW(), and the next reaper pass would put it straight back
	// in the trash. Restoring means the user wants the file, which means the
	// lifetime that ran out no longer applies. A TTL still in the future is
	// left alone; that one has not made its decision yet.
	if err := m.q.RestoreFile(ctx, sqlc.RestoreFileParams{ID: fileID, FolderID: folderID, Name: name}); err != nil {
		return "", fmt.Errorf("failed to restore file: %w", err)
	}

	return name, nil
}

func (m *projectMutation) restoreFolder(ctx context.Context, folderID uuid.UUID) (string, error) {
	projectID := m.projectID
	row, err := m.q.GetTrashedFolderForRestore(ctx, sqlc.GetTrashedFolderForRestoreParams{ID: folderID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed folder: %w", err)
	}
	name, oldPath, deletedAt := row.Name, row.Path, TimestamptzToTime(row.DeletedAt)
	parentID, parentDeleted := NullableToUUIDPtr(row.ParentID), row.ParentDeleted

	// Everything the restore would bring back, which is what the quota has to
	// account for. Only rows trashed in the same act come back; a file trashed
	// separately stays its own entry and is not restored here.
	var incoming int64
	incoming64, err := m.q.RestoreFolderIncomingSize(ctx, sqlc.RestoreFolderIncomingSizeParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt)})
	incoming = incoming64
	if err != nil {
		return "", fmt.Errorf("failed to size the restore: %w", err)
	}

	if err := m.checkRestoreFitsQuota(ctx, incoming); err != nil {
		return "", err
	}

	// A missing or trashed parent means the root, exactly as for a file.
	if parentID == nil || parentDeleted {
		root, err := getRootFolder(ctx, m.q, projectID)
		if err != nil {
			return "", err
		}
		parentID = &root.ID
	}

	parent, err := m.lockFolder(ctx, *parentID, ErrInvalidEntryParent)
	if err != nil {
		return "", fmt.Errorf("failed to lock restore parent: %w", err)
	}

	name, err = chooseEntryName(ctx, m.q, *parentID, name, model.ResourceTypeFolder, model.UploadConflictKeepBoth)
	if err != nil {
		return "", err
	}

	newPath := entryPath(parent.Path, name)
	if err := m.q.RestoreFolder(ctx, sqlc.RestoreFolderParams{ID: folderID, ParentID: UUIDToNullable(parentID), Name: name, Path: newPath}); err != nil {
		return "", fmt.Errorf("failed to restore folder: %w", err)
	}

	// Descendants' paths move whether or not they are coming back with it: a
	// row still in the trash beneath this folder has to keep describing where
	// it actually sits, or restoring it later would put it somewhere its
	// parent chain never was.
	if newPath != oldPath {
		if _, err := m.q.MoveRestoredFolderDescendants(ctx, sqlc.MoveRestoredFolderDescendantsParams{ID: folderID, NewPath: newPath, OldPath: oldPath}); err != nil {
			return "", fmt.Errorf("failed to move restored subtree: %w", err)
		}
	}

	// Only what went into the trash in the same act comes back out of it.
	if _, err := m.q.RestoreFolderSubtree(ctx, sqlc.RestoreFolderSubtreeParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt)}); err != nil {
		return "", fmt.Errorf("failed to restore subtree: %w", err)
	}

	if _, err := m.q.RestoreFolderFiles(ctx, sqlc.RestoreFolderFilesParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt)}); err != nil {
		return "", fmt.Errorf("failed to restore subtree contents: %w", err)
	}

	return name, nil
}

// Purge removes a trash entry and queues unreferenced objects in the same
// transaction. After commit no other pass knows which keys the entry held.
func (r *TreeStore) Purge(ctx context.Context, projectID, id uuid.UUID, kind model.ResourceType) ([]string, error) {
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) ([]string, error) {
		keys, err := purgeTx(ctx, m.q, projectID, id, kind)
		if err != nil || len(keys) == 0 {
			return keys, err
		}
		backend, err := m.q.GetProjectStorageBackend(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("failed to load purge storage backend: %w", err)
		}
		if err := enqueueObjectDeletions(ctx, m.q, model.StorageBackend(backend), keys, pgtype.Timestamptz{}); err != nil {
			return nil, fmt.Errorf("failed to queue purged objects: %w", err)
		}
		return keys, nil
	})
}

func purgeFileTx(ctx context.Context, q *sqlc.Queries, projectID, fileID uuid.UUID) (string, error) {
	key, err := q.PurgeFile(ctx, sqlc.PurgeFileParams{ID: fileID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to purge file: %w", err)
	}

	return key, nil
}

func purgeFolderTx(ctx context.Context, q *sqlc.Queries, projectID, folderID uuid.UUID) ([]string, error) {
	if _, err := q.GetTrashedFolderForPurge(ctx, sqlc.GetTrashedFolderForPurgeParams{ID: folderID, ProjectID: projectID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to lock folder for purge: %w", err)
	}

	rows, err := q.ListFolderStorageKeys(ctx, folderID)
	if err != nil {
		return nil, fmt.Errorf("failed to list purged objects: %w", err)
	}

	if err := q.PurgeFolder(ctx, folderID); err != nil {
		return nil, fmt.Errorf("failed to purge folder: %w", err)
	}

	return rows, nil
}

func purgeTx(ctx context.Context, q *sqlc.Queries, projectID, id uuid.UUID, kind model.ResourceType) ([]string, error) {
	if kind == model.ResourceTypeFolder {
		return purgeFolderTx(ctx, q, projectID, id)
	}
	key, err := purgeFileTx(ctx, q, projectID, id)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, nil
	}
	return []string{key}, nil
}

// ExpiredTrashEntry identifies a trash root past its retention window.
type ExpiredTrashEntry struct {
	ID           uuid.UUID
	Kind         model.ResourceType
	DeletedAt    time.Time
	ProjectID    uuid.UUID
	OriginalPath string
}

// ListExpired returns trash entries deleted before cutoff, across every
// project. Only roots: purging a folder takes its subtree with it, so listing
// the subtree separately would have the sweep delete the same rows twice.
func (r *TreeStore) ListExpired(ctx context.Context, cutoff time.Time, after *ExpiredTrashEntry, limit int) ([]*ExpiredTrashEntry, error) {
	params := sqlc.ListExpiredTrashParams{Cutoff: TimeToTimestamptz(cutoff), BatchSize: int32(limit)}
	if after != nil {
		params.AfterDeletedAt = TimeToTimestamptz(after.DeletedAt)
		params.AfterID = UUIDToNullable(&after.ID)
		params.AfterKind = string(after.Kind)
	}
	rows, err := r.db.Queries.ListExpiredTrash(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list expired trash: %w", err)
	}
	var entries []*ExpiredTrashEntry
	for _, row := range rows {
		entries = append(entries, &ExpiredTrashEntry{Kind: model.ResourceType(row.Kind), ID: row.ID, DeletedAt: TimestamptzToTime(row.DeletedAt), ProjectID: row.ProjectID, OriginalPath: row.OriginalPath})
	}
	return entries, nil
}
