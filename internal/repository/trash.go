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
var ErrTrashEntryNotFound = errors.New("trash entry not found")

type TrashEntry struct {
	ID   uuid.UUID          `json:"id"`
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

// CountTrash counts everything that ListTrash can return.
func (r *TreeStore) CountTrash(ctx context.Context, projectID uuid.UUID) (int, error) {
	total, err := r.db.Queries.CountTrashRoots(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("failed to count trash: %w", err)
	}
	return int(total), nil
}

// ListTrash returns a part of a project's trash, newest first.
func (r *TreeStore) ListTrash(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]*TrashEntry, error) {
	rows, err := r.db.Queries.ListTrashRoots(ctx, sqlc.ListTrashRootsParams{ProjectID: projectID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, fmt.Errorf("failed to list trash: %w", err)
	}
	entries := make([]*TrashEntry, 0, len(rows))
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
func (r *TreeStore) TrashFile(ctx context.Context, projectID, fileID, userID uuid.UUID, check authorization.FileMutationCheck, audit AuditEvent[*FileWithPath]) error {
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		file, err := m.lockFileInProject(ctx, fileID, check, ErrTrashEntryNotFound)
		if err != nil {
			return err
		}
		tag, err := m.q.TrashFile(ctx, sqlc.TrashFileParams{ID: fileID, ProjectID: projectID, DeletedBy: UUIDToNullable(&userID)})
		if err != nil {
			return fmt.Errorf("failed to trash file: %w", err)
		}
		if tag == 0 {
			return ErrTrashEntryNotFound
		}
		return recordChange(ctx, r, m, audit, file)
	})
}

func (m *projectMutation) checkRestoreQuota(ctx context.Context, charges []quotaCharge) error {
	var incoming int64
	owners := make([]uuid.UUID, 0, len(charges))
	for _, charge := range charges {
		incoming += charge.bytes
		owners = append(owners, charge.userID)
	}
	if err := m.lockQuotaOwners(ctx, owners); err != nil {
		return err
	}
	return m.checkStorageQuotas(ctx, charges, incoming, uploadReservation{})
}

// TrashExpired gives TTL-expired files the full trash retention window. It
// takes the same project lock as MOVE to keep the two operations from
// locking the source and destination in opposite orders.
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

// TrashFolder checks and stamps the subtree in one transaction.
func (r *TreeStore) TrashFolder(ctx context.Context, projectID, folderID, userID uuid.UUID, check authorization.FolderMutationCheck, audit AuditEvent[*model.Folder]) error {
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		row, err := m.lockMutableFolder(ctx, folderID, ErrTrashEntryNotFound)
		if err != nil {
			return err
		}
		if err := m.checkFolder(ctx, row, check); err != nil {
			return err
		}
		if err := trashFolderSubtreeTx(ctx, m.q, folderID, userID); err != nil {
			return err
		}
		return recordChange(ctx, r, m, audit, folderToModel(row))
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

type RestoredEntry struct {
	Name string
	Path string
}

// RestoreTrashEntry puts an entry back and reports its destination.
func (r *TreeStore) RestoreTrashEntry(ctx context.Context, projectID, id uuid.UUID, kind model.ResourceType, expiryLimit *time.Time, check func(context.Context, authorization.TxAccess) error, audit AuditEvent[RestoredEntry]) (RestoredEntry, error) {
	restored, err := mutateProject(ctx, r.db, projectID, true, func(m *projectMutation) (RestoredEntry, error) {
		if err := check(ctx, &txAccess{queries: m.q}); err != nil {
			return RestoredEntry{}, err
		}
		restore := m.restoreFile
		if kind == model.ResourceTypeFolder {
			restore = m.restoreFolder
		}
		restored, err := restore(ctx, id, expiryLimit)
		if err != nil {
			return RestoredEntry{}, err
		}
		return restored, recordChange(ctx, r, m, audit, restored)
	})
	if errors.Is(err, ErrProjectNotFound) {
		return RestoredEntry{}, ErrTrashEntryNotFound
	}
	return restored, err
}

func (m *projectMutation) restoreFile(ctx context.Context, fileID uuid.UUID, expiryLimit *time.Time) (RestoredEntry, error) {
	projectID := m.projectID
	row, err := m.q.GetTrashedFileForRestore(ctx, sqlc.GetTrashedFileForRestoreParams{ID: fileID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RestoredEntry{}, ErrTrashEntryNotFound
		}
		return RestoredEntry{}, fmt.Errorf("failed to load trashed file: %w", err)
	}
	name, folderID, folderDeleted := row.Name, row.FolderID, row.FolderDeleted
	sizes, err := m.q.RestoreFileIncomingSizes(ctx, fileID)
	if err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to size the restore: %w", err)
	}
	charges := make([]quotaCharge, 0, len(sizes))
	for _, size := range sizes {
		charges = append(charges, quotaCharge{userID: size.UploadedBy, bytes: size.SizeBytes})
	}
	if err := m.checkRestoreQuota(ctx, charges); err != nil {
		return RestoredEntry{}, err
	}

	// The folder it came from may be in the trash itself, or may have been
	// purged out from under it. Landing at the project root is better than
	// refusing: the file is what the user asked for back, and they can move it
	// afterwards.
	if folderDeleted {
		root, err := getRootFolder(ctx, m.q, projectID)
		if err != nil {
			return RestoredEntry{}, err
		}
		folderID = root.ID
	}

	parent, err := m.lockFolder(ctx, folderID, ErrInvalidEntryParent)
	if err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to lock restore parent: %w", err)
	}

	name, err = chooseEntryName(ctx, m.q, folderID, name, model.ResourceTypeFile, model.UploadConflictKeepBoth)
	if err != nil {
		return RestoredEntry{}, err
	}

	// Give restored files a new expiry if the old one elapsed and a cap applies.
	if err := m.q.RestoreFile(ctx, sqlc.RestoreFileParams{ID: fileID, FolderID: folderID, Name: name, ExpiryLimit: TimePtrToTimestamptz(expiryLimit)}); err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to restore file: %w", err)
	}

	return RestoredEntry{Name: name, Path: entryPath(parent.Path, name)}, nil
}

func (m *projectMutation) restoreFolder(ctx context.Context, folderID uuid.UUID, expiryLimit *time.Time) (RestoredEntry, error) {
	projectID := m.projectID
	row, err := m.q.GetTrashedFolderForRestore(ctx, sqlc.GetTrashedFolderForRestoreParams{ID: folderID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RestoredEntry{}, ErrTrashEntryNotFound
		}
		return RestoredEntry{}, fmt.Errorf("failed to load trashed folder: %w", err)
	}
	name, oldPath, deletedAt := row.Name, row.Path, TimestamptzToTime(row.DeletedAt)
	parentID, parentDeleted := NullableToUUIDPtr(row.ParentID), row.ParentDeleted

	// Everything the restore would bring back, which is what the quota has to
	// account for. Only rows trashed in the same act come back; a file trashed
	// separately stays its own entry and is not restored here.
	sizes, err := m.q.RestoreFolderIncomingSizes(ctx, sqlc.RestoreFolderIncomingSizesParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt)})
	if err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to size the restore: %w", err)
	}
	charges := make([]quotaCharge, 0, len(sizes))
	for _, size := range sizes {
		charges = append(charges, quotaCharge{userID: size.UploadedBy, bytes: size.SizeBytes})
	}
	if err := m.checkRestoreQuota(ctx, charges); err != nil {
		return RestoredEntry{}, err
	}

	if parentID == nil || parentDeleted {
		root, err := getRootFolder(ctx, m.q, projectID)
		if err != nil {
			return RestoredEntry{}, err
		}
		parentID = &root.ID
	}

	parent, err := m.lockFolder(ctx, *parentID, ErrInvalidEntryParent)
	if err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to lock restore parent: %w", err)
	}

	name, err = chooseEntryName(ctx, m.q, *parentID, name, model.ResourceTypeFolder, model.UploadConflictKeepBoth)
	if err != nil {
		return RestoredEntry{}, err
	}

	newPath := entryPath(parent.Path, name)
	if err := m.q.RestoreFolder(ctx, sqlc.RestoreFolderParams{ID: folderID, ParentID: UUIDToNullable(parentID), Name: name, Path: newPath}); err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to restore folder: %w", err)
	}

	// Descendants' paths move whether or not they are coming back with it: a
	// row still in the trash beneath this folder has to keep describing where
	// it actually sits, or restoring it later would put it somewhere its
	// parent chain never was.
	if newPath != oldPath {
		if _, err := m.q.MoveRestoredFolderDescendants(ctx, sqlc.MoveRestoredFolderDescendantsParams{ID: folderID, NewPath: newPath, OldPath: oldPath}); err != nil {
			return RestoredEntry{}, fmt.Errorf("failed to move restored subtree: %w", err)
		}
	}

	if _, err := m.q.RestoreFolderSubtree(ctx, sqlc.RestoreFolderSubtreeParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt)}); err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to restore subtree: %w", err)
	}

	if _, err := m.q.RestoreFolderFiles(ctx, sqlc.RestoreFolderFilesParams{ID: folderID, DeletedAt: TimeToTimestamptz(deletedAt), ExpiryLimit: TimePtrToTimestamptz(expiryLimit)}); err != nil {
		return RestoredEntry{}, fmt.Errorf("failed to restore subtree contents: %w", err)
	}

	return RestoredEntry{Name: name, Path: newPath}, nil
}

// Purge removes a trash entry and queues unreferenced objects in the same
// transaction. After commit no other pass knows which keys the entry held.
// The audit event gets those keys.
func (r *TreeStore) Purge(ctx context.Context, projectID, id uuid.UUID, kind model.ResourceType, check func(context.Context, authorization.TxAccess) error, audit AuditEvent[[]string]) error {
	return r.db.mutateProject(ctx, projectID, false, func(m *projectMutation) error {
		if err := check(ctx, &txAccess{queries: m.q}); err != nil {
			return err
		}
		keys, err := m.purgeAndQueueObjects(ctx, id, kind)
		if err != nil {
			return err
		}
		return recordChange(ctx, r, m, audit, keys)
	})
}

func (r *TreeStore) PurgeExpired(ctx context.Context, entry *ExpiredTrashEntry, cutoff time.Time) ([]string, error) {
	return mutateProject(ctx, r.db, entry.ProjectID, false, func(m *projectMutation) ([]string, error) {
		allowed, err := canPurgeExpiredWorkspaceEntry(ctx, m.q, entry.ProjectID, entry.ID, cutoff)
		if err != nil {
			return nil, fmt.Errorf("check personal workspace retention: %w", err)
		}
		if !allowed {
			return nil, ErrTrashEntryNotFound
		}
		keys, err := m.purgeAndQueueObjects(ctx, entry.ID, entry.Kind)
		if err != nil {
			return nil, err
		}
		if err := m.q.DeletePurgedPersonalWorkspace(ctx, entry.ProjectID); err != nil {
			return nil, fmt.Errorf("remove purged personal workspace: %w", err)
		}
		return keys, nil
	})
}

func (m *projectMutation) purgeAndQueueObjects(ctx context.Context, id uuid.UUID, kind model.ResourceType) ([]string, error) {
	keys, err := purgeTx(ctx, m.q, m.projectID, id, kind)
	if err != nil || len(keys) == 0 {
		return keys, err
	}
	backend, err := m.q.GetProjectStorageBackend(ctx, m.projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to load purge storage backend: %w", err)
	}
	if err := enqueueObjectDeletions(ctx, m.q, model.StorageBackend(backend), keys, pgtype.Timestamptz{}); err != nil {
		return nil, fmt.Errorf("failed to queue purged objects: %w", err)
	}
	return keys, nil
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
	// Shares name their item without a foreign key, so nothing else removes them.
	if err := q.DeletePurgedEntryShares(ctx, id); err != nil {
		return nil, fmt.Errorf("failed to remove shares of purged entry: %w", err)
	}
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
