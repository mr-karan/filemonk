package repository

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// ErrTrashEntryNotFound means the id names nothing in this project's trash.
var ErrTrashEntryNotFound = errors.New("trash entry not found")

// ErrCannotTrashRoot means the caller tried to delete a project's root folder,
// which is a refusal rather than a fault — the handler answers 403 rather than
// reporting a server error for something the caller did.
var ErrCannotTrashRoot = errors.New("cannot trash the root folder")

// Kinds of thing that can sit in the trash. The API takes one id and has to
// work out which table it belongs to, so the kind travels with every row.
const (
	TrashKindFile   = "file"
	TrashKindFolder = "folder"
)

// TrashEntry is one thing a user deleted, as the trash page shows it.
type TrashEntry struct {
	ID uuid.UUID `json:"id"`
	// Kind is "file" or "folder".
	Kind string `json:"kind"`
	Name string `json:"name"`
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

// TrashRepository stamps, lists, restores and purges deleted rows.
//
// It owns every query that deliberately looks at deleted_at IS NOT NULL.
// Everywhere else in this package the predicate points the other way.
type TrashRepository struct {
	db *DB
}

func NewTrashRepository(db *DB) *TrashRepository {
	return &TrashRepository{db: db}
}

// TrashListLimit caps how much of a project's trash one page shows. Past this
// the answer is retention, not scrolling.
//
// It lives here, with the query it bounds, because the API and the rendered
// page each had their own copy of the number and a comment saying it matched
// the other one — which is the comment you write when nothing enforces it.
const TrashListLimit = 500

// List returns what a project's trash holds, newest first.
func (r *TrashRepository) List(ctx context.Context, projectID uuid.UUID, limit int) ([]*TrashEntry, error) {
	rows, err := r.db.Queries.ListTrashRoots(ctx, sqlc.ListTrashRootsParams{ProjectID: projectID, Limit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("failed to list trash: %w", err)
	}
	var entries []*TrashEntry
	for _, row := range rows {
		entries = append(entries, &TrashEntry{Kind: row.Kind, ID: row.ID, Name: row.Name, OriginalPath: row.OriginalPath, SizeBytes: row.SizeBytes, DeletedByName: row.DeletedByName, DeletedAt: database.TimestamptzToTime(row.DeletedAt)})
	}
	return entries, nil
}

// Get resolves one id in a project's trash, telling the caller which table it
// came from. Returns ErrTrashEntryNotFound when the id names nothing trashed
// here — including when it names a live row, which a restore must not touch.
func (r *TrashRepository) Get(ctx context.Context, projectID, id uuid.UUID) (*TrashEntry, error) {
	row, err := r.db.Queries.GetTrashEntry(ctx, sqlc.GetTrashEntryParams{ProjectID: projectID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to get trash entry: %w", err)
	}

	return &TrashEntry{Kind: row.Kind, ID: row.ID, Name: row.Name, OriginalPath: row.OriginalPath, SizeBytes: row.SizeBytes, DeletedByName: row.DeletedByName, DeletedAt: database.TimestamptzToTime(row.DeletedAt)}, nil
}

// TrashFile stamps one file. The object it points at is left alone: that is
// the whole point, and purge is the only thing that touches storage.
func (r *TrashRepository) TrashFile(ctx context.Context, projectID, fileID, userID uuid.UUID) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin file trash: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)

	// The same lock every other entry write takes. This was the last one-
	// statement entry mutation outside it.
	if err := queries.LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for file trash: %w", err)
	}

	tag, err := queries.TrashFile(ctx, sqlc.TrashFileParams{ID: fileID, ProjectID: projectID, DeletedBy: database.UUIDToNullable(&userID)})
	if err != nil {
		return fmt.Errorf("failed to trash file: %w", err)
	}
	if tag == 0 {
		return ErrTrashEntryNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit file trash: %w", err)
	}

	return nil
}

// TrashFileChecked is TrashFile for a caller whose authority over the file
// depends on where it sits.
//
// A share grant reaches a file through its folder, so the file can leave that
// reach either by moving itself or by its folder moving. Both locks are taken
// before check runs: the folder advisory lock serializes folder relocation, the
// file row lock serializes a direct move.
func (r *TrashRepository) TrashFileChecked(ctx context.Context, projectID, fileID, userID uuid.UUID, check FileMutationCheck) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin file trash: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := r.db.Queries.WithTx(tx)

	if err := q.LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for file trash: %w", err)
	}

	folderID, err := q.LockFileForTrash(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTrashEntryNotFound
		}
		return fmt.Errorf("failed to lock file for trash: %w", err)
	}

	// Scope, re-established after the join-free lock, so a file in another
	// project is refused before its authorization is even considered.
	owner, err := q.GetFolderProject(ctx, folderID)
	if err != nil || owner != projectID {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("failed to resolve file project: %w", err)
		}
		return ErrTrashEntryNotFound
	}

	if check != nil {
		snapshot := FileSnapshot{ID: fileID, ProjectID: projectID, FolderID: folderID}
		if err := check(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
			return err
		}
	}

	tag, err := q.TrashFile(ctx, sqlc.TrashFileParams{ID: fileID, ProjectID: projectID, DeletedBy: database.UUIDToNullable(&userID)})
	if err != nil {
		return fmt.Errorf("failed to trash file: %w", err)
	}
	if tag == 0 {
		return ErrTrashEntryNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit file trash: %w", err)
	}

	return nil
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
// The limit is taken by the caller, immediately after the advisory lock and
// before any row lock, so restores keep the same order as every other path:
// advisory, then quota, then rows. Taking it here instead would put a row lock
// in front of the project row and let a restore and a project deletion hold
// each other's next lock.
func checkRestoreFitsQuota(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, limit *int64, incoming int64) error {
	if incoming <= 0 {
		return nil
	}
	return checkQuotaTx(ctx, tx, projectID, limit, incoming)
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
func (r *TrashRepository) TrashExpired(ctx context.Context, limit int) (int, error) {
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

func (r *TrashRepository) trashExpiredForProject(ctx context.Context, projectID uuid.UUID, limit int) (int, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to begin expiry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queries := r.db.Queries.WithTx(tx)
	if err := queries.LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return 0, fmt.Errorf("failed to lock project for expiry: %w", err)
	}

	tag, err := queries.TrashExpiredFilesForProject(ctx, sqlc.TrashExpiredFilesForProjectParams{ProjectID: projectID, Limit: int32(limit)})
	if err != nil {
		return 0, fmt.Errorf("failed to trash expired files: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("failed to commit expiry: %w", err)
	}

	return int(tag), nil
}

// TrashFolder stamps a folder, every folder beneath it and every file in any
// of them, in one transaction.
//
// It takes the same per-project advisory lock Relocate does. A delete and a
// relocation are both tree-wide mutations: the subtree is discovered by
// walking parent_id, and a rename committing halfway through would leave this
// stamping a set of rows that no longer describes the folder the user
// deleted. The lock is transaction-scoped, so it goes with the commit.
//
// Both statements read NOW(), which is the transaction's clock rather than the
// statement's — so every row lands on the same instant. Restore relies on that
// exact equality to know what was deleted together.
// TrashFolder moves a folder and its subtree to the trash.
func (r *TrashRepository) TrashFolder(ctx context.Context, projectID, folderID, userID uuid.UUID) error {
	return r.trashFolder(ctx, projectID, folderID, userID, nil)
}

// TrashFolderChecked is TrashFolder for a caller whose authority depends on
// where the folder sits, or on what sits beneath it.
//
// check re-establishes that authority from inside this transaction, after the
// lock is held and against the subtree as it is at that moment. Both facts a
// share grant turns on can change under a caller: the folder can be moved out
// of the grant, and a separately granted folder can be moved into the subtree
// about to be trashed. Checking either beforehand answers a question about a
// tree that no longer exists.
func (r *TrashRepository) TrashFolderChecked(ctx context.Context, projectID, folderID, userID uuid.UUID, check FolderMutationCheck) error {
	return r.trashFolder(ctx, projectID, folderID, userID, check)
}

func (r *TrashRepository) trashFolder(ctx context.Context, projectID, folderID, userID uuid.UUID, check FolderMutationCheck) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin folder trash: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := sqlc.New(tx).LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for trash: %w", err)
	}

	folderPath, err := sqlc.New(tx).GetLiveFolderPathForProjectForUpdate(ctx, sqlc.GetLiveFolderPathForProjectForUpdateParams{ID: folderID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTrashEntryNotFound
		}
		return fmt.Errorf("failed to lock folder for trash: %w", err)
	}

	if folderPath == "/" {
		return ErrCannotTrashRoot
	}

	if check != nil {
		snapshot := FolderSnapshot{ID: folderID, ProjectID: projectID, Path: folderPath}
		if err := check(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
			return err
		}
	}

	if err := trashFolderSubtreeTx(ctx, sqlc.New(tx), folderID, userID); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit folder trash: %w", err)
	}

	return nil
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
	stamp := database.TimeToTimestamptz(deletedAt)

	if _, err := q.TrashFolderSubtree(ctx, sqlc.TrashFolderSubtreeParams{ID: folderID, DeletedBy: database.UUIDToNullable(&userID), DeletedAt: stamp}); err != nil {
		return fmt.Errorf("failed to trash folder subtree: %w", err)
	}

	// Rows already in the trash keep their earlier stamp, so something deleted
	// on its own last week stays its own trash entry rather than being
	// absorbed into today's delete.
	if _, err := q.TrashFolderFiles(ctx, sqlc.TrashFolderFilesParams{ID: folderID, DeletedBy: database.UUIDToNullable(&userID), DeletedAt: stamp}); err != nil {
		return fmt.Errorf("failed to trash folder contents: %w", err)
	}

	return nil
}

// RestoreFile puts a file back, and reports the name it came back under.
func (r *TrashRepository) RestoreFile(ctx context.Context, projectID, fileID uuid.UUID) (string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin file restore: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := sqlc.New(tx).LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return "", fmt.Errorf("failed to lock project for restore: %w", err)
	}

	limit, err := lockProjectQuota(ctx, tx, projectID)
	if err != nil {
		// A project that is already gone has nothing in its trash, which is the
		// answer the caller was asking for. Taking the quota lock before the
		// lookup must not turn that into a server error.
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", err
	}

	row, err := sqlc.New(tx).GetTrashedFileForRestore(ctx, sqlc.GetTrashedFileForRestoreParams{ID: fileID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed file: %w", err)
	}
	name, folderID, folderDeleted, sizeBytes := row.Name, row.FolderID, row.FolderDeleted, row.SizeBytes

	if err := checkRestoreFitsQuota(ctx, tx, projectID, limit, sizeBytes); err != nil {
		return "", err
	}

	// The folder it came from may be in the trash itself, or may have been
	// purged out from under it. Landing at the project root is better than
	// refusing: the file is what the user asked for back, and they can move it
	// afterwards.
	if folderDeleted {
		folderID, err = r.rootFolderID(ctx, tx, projectID)
		if err != nil {
			return "", err
		}
	}

	name, err = r.freeFileName(ctx, tx, folderID, name)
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
	if err := sqlc.New(tx).RestoreFile(ctx, sqlc.RestoreFileParams{ID: fileID, FolderID: folderID, Name: name}); err != nil {
		return "", fmt.Errorf("failed to restore file: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("failed to commit file restore: %w", err)
	}

	return name, nil
}

// RestoreFolder puts a folder and everything trashed with it back, and reports
// the name it came back under.
func (r *TrashRepository) RestoreFolder(ctx context.Context, projectID, folderID uuid.UUID) (string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin folder restore: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Same lock as Relocate and TrashFolder: this rewrites a subtree's paths,
	// which is the operation that lock exists for.
	if err := sqlc.New(tx).LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return "", fmt.Errorf("failed to lock project for restore: %w", err)
	}

	limit, err := lockProjectQuota(ctx, tx, projectID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", err
	}

	row, err := sqlc.New(tx).GetTrashedFolderForRestore(ctx, sqlc.GetTrashedFolderForRestoreParams{ID: folderID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed folder: %w", err)
	}
	name, oldPath, deletedAt := row.Name, row.Path, database.TimestamptzToTime(row.DeletedAt)
	parentID, parentDeleted := database.NullableToUUIDPtr(row.ParentID), row.ParentDeleted

	// Everything the restore would bring back, which is what the quota has to
	// account for. Only rows trashed in the same act come back; a file trashed
	// separately stays its own entry and is not restored here.
	var incoming int64
	incoming64, err := sqlc.New(tx).RestoreFolderIncomingSize(ctx, sqlc.RestoreFolderIncomingSizeParams{ID: folderID, DeletedAt: database.TimeToTimestamptz(deletedAt)})
	incoming = incoming64
	if err != nil {
		return "", fmt.Errorf("failed to size the restore: %w", err)
	}

	if err := checkRestoreFitsQuota(ctx, tx, projectID, limit, incoming); err != nil {
		return "", err
	}

	// A missing or trashed parent means the root, exactly as for a file.
	if parentID == nil || parentDeleted {
		rootID, err := r.rootFolderID(ctx, tx, projectID)
		if err != nil {
			return "", err
		}
		parentID = &rootID
	}

	var parentPath string
	parentPath, err = sqlc.New(tx).GetLiveFolderPathForUpdate(ctx, *parentID)
	if err != nil {
		return "", fmt.Errorf("failed to lock restore parent: %w", err)
	}

	name, newPath, err := r.freeFolderPath(ctx, tx, *parentID, parentPath, name)
	if err != nil {
		return "", err
	}

	if err := sqlc.New(tx).RestoreFolder(ctx, sqlc.RestoreFolderParams{ID: folderID, ParentID: database.UUIDToNullable(parentID), Name: name, Path: newPath}); err != nil {
		return "", fmt.Errorf("failed to restore folder: %w", err)
	}

	// Descendants' paths move whether or not they are coming back with it: a
	// row still in the trash beneath this folder has to keep describing where
	// it actually sits, or restoring it later would put it somewhere its
	// parent chain never was.
	if newPath != oldPath {
		if _, err := sqlc.New(tx).MoveRestoredFolderDescendants(ctx, sqlc.MoveRestoredFolderDescendantsParams{ID: folderID, Column2: newPath, Column3: oldPath}); err != nil {
			return "", fmt.Errorf("failed to move restored subtree: %w", err)
		}
	}

	// Only what went into the trash in the same act comes back out of it.
	if _, err := sqlc.New(tx).RestoreFolderSubtree(ctx, sqlc.RestoreFolderSubtreeParams{ID: folderID, DeletedAt: database.TimeToTimestamptz(deletedAt)}); err != nil {
		return "", fmt.Errorf("failed to restore subtree: %w", err)
	}

	if _, err := sqlc.New(tx).RestoreFolderFiles(ctx, sqlc.RestoreFolderFilesParams{ID: folderID, DeletedAt: database.TimeToTimestamptz(deletedAt)}); err != nil {
		return "", fmt.Errorf("failed to restore subtree contents: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("failed to commit folder restore: %w", err)
	}

	return name, nil
}

// Restore puts one entry back, whichever kind it is.
//
// The kind is passed rather than looked up because both callers already hold
// the entry. What this removes is the dispatch itself: "if folder then A else
// B" was written out at each call site, which is a decision about the trash
// leaking into everything that uses it.
func (r *TrashRepository) Restore(ctx context.Context, projectID, id uuid.UUID, kind string) (string, error) {
	if kind == TrashKindFolder {
		return r.RestoreFolder(ctx, projectID, id)
	}
	return r.RestoreFile(ctx, projectID, id)
}

// Purge destroys one entry, whichever kind it is, and hands back every object
// key left unreferenced.
//
// A file yields at most one key and a folder yields many, so each caller was
// also wrapping the single key into a slice by hand — twice, in the handler and
// in the reaper. Both now get a slice.
func (r *TrashRepository) Purge(ctx context.Context, projectID, id uuid.UUID, kind string) ([]string, error) {
	if kind == TrashKindFolder {
		return r.PurgeFolder(ctx, projectID, id)
	}

	key, err := r.PurgeFile(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, nil
	}
	return []string{key}, nil
}

// PurgeWithCleanup removes a trash entry and records all unreferenced objects
// for deletion in the same transaction. A committed purge without a queue row
// is unrecoverable: no later pass knows which bytes the deleted database rows
// used to reference.
func (r *TrashRepository) PurgeWithCleanup(
	ctx context.Context,
	projectID, id uuid.UUID,
	kind string,
	backend model.StorageBackend,
	deletions *ObjectDeletionRepository,
) ([]string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin trash purge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	keys, err := r.purgeTx(ctx, tx, projectID, id, kind)
	if err != nil {
		return nil, err
	}
	if err := deletions.EnqueueAtTx(ctx, tx, backend, keys, time.Now().Add(ObjectDeletionGrace)); err != nil {
		return nil, fmt.Errorf("failed to queue purged objects: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit trash purge: %w", err)
	}
	return keys, nil
}

// PurgeFile removes the row and hands back the key of the object that now has
// nothing pointing at it. The caller deletes the object; doing it here would
// mean deleting bytes for a transaction that might still roll back.
func (r *TrashRepository) PurgeFile(ctx context.Context, projectID, fileID uuid.UUID) (string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin file purge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	key, err := r.purgeFileTx(ctx, tx, projectID, fileID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("failed to commit file purge: %w", err)
	}
	return key, nil
}

func (r *TrashRepository) purgeFileTx(ctx context.Context, tx pgx.Tx, projectID, fileID uuid.UUID) (string, error) {
	// The folder purge already takes this; the single-file one did not, and a
	// purge queues object keys for deletion while a project deletion queues the
	// same keys and then cascades the rows away. Each then waits on what the
	// other holds, and Postgres settles it by killing one.
	if err := sqlc.New(tx).LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return "", fmt.Errorf("failed to lock project for purge: %w", err)
	}

	key, err := sqlc.New(tx).PurgeFile(ctx, sqlc.PurgeFileParams{ID: fileID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to purge file: %w", err)
	}

	return key, nil
}

// PurgeFolder removes a trashed folder and everything the cascade takes with
// it, and hands back every object key that goes unreferenced as a result.
//
// The keys are collected for the whole subtree, not only for the rows trashed
// in the same act: the foreign key cascades on parent_id and folder_id, so a
// file trashed separately last week goes too, and its object would be stranded
// if it were not in this list.
func (r *TrashRepository) PurgeFolder(ctx context.Context, projectID, folderID uuid.UUID) ([]string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin folder purge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	keys, err := r.purgeFolderTx(ctx, tx, projectID, folderID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit folder purge: %w", err)
	}
	return keys, nil
}

func (r *TrashRepository) purgeFolderTx(ctx context.Context, tx pgx.Tx, projectID, folderID uuid.UUID) ([]string, error) {
	if err := sqlc.New(tx).LockProjectForTrashMutation(ctx, sqlc.LockProjectForTrashMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return nil, fmt.Errorf("failed to lock project for purge: %w", err)
	}

	if _, err := sqlc.New(tx).GetTrashedFolderForPurge(ctx, sqlc.GetTrashedFolderForPurgeParams{ID: folderID, ProjectID: projectID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to lock folder for purge: %w", err)
	}

	rows, err := sqlc.New(tx).ListFolderStorageKeys(ctx, folderID)
	if err != nil {
		return nil, fmt.Errorf("failed to list purged objects: %w", err)
	}

	keys := append([]string(nil), rows...)

	if err := sqlc.New(tx).PurgeFolder(ctx, folderID); err != nil {
		return nil, fmt.Errorf("failed to purge folder: %w", err)
	}

	return keys, nil
}

func (r *TrashRepository) purgeTx(ctx context.Context, tx pgx.Tx, projectID, id uuid.UUID, kind string) ([]string, error) {
	if kind == TrashKindFolder {
		return r.purgeFolderTx(ctx, tx, projectID, id)
	}
	key, err := r.purgeFileTx(ctx, tx, projectID, id)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, nil
	}
	return []string{key}, nil
}

// ExpiredTrashEntry is one thing past its retention window, with the backend
// its objects live on so the sweep can delete them.
type ExpiredTrashEntry struct {
	TrashEntry
	ProjectID uuid.UUID
	Backend   string
}

// ListExpired returns trash entries deleted before cutoff, across every
// project. Only roots: purging a folder takes its subtree with it, so listing
// the subtree separately would have the sweep delete the same rows twice.
func (r *TrashRepository) ListExpired(ctx context.Context, cutoff time.Time, after *ExpiredTrashEntry, limit int) ([]*ExpiredTrashEntry, error) {
	params := sqlc.ListExpiredTrashParams{Cutoff: database.TimeToTimestamptz(cutoff), BatchSize: int32(limit)}
	if after != nil {
		params.AfterDeletedAt = database.TimeToTimestamptz(after.DeletedAt)
		params.AfterID = database.UUIDToNullable(&after.ID)
		params.AfterKind = after.Kind
	}
	rows, err := r.db.Queries.ListExpiredTrash(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list expired trash: %w", err)
	}
	var entries []*ExpiredTrashEntry
	for _, row := range rows {
		entries = append(entries, &ExpiredTrashEntry{TrashEntry: TrashEntry{Kind: row.Kind, ID: row.ID, Name: row.Name, OriginalPath: row.OriginalPath, SizeBytes: row.SizeBytes, DeletedAt: database.TimestamptzToTime(row.DeletedAt)}, ProjectID: row.ProjectID, Backend: string(row.Backend)})
	}
	return entries, nil
}

// rootFolderID finds the project's root, which is where anything whose parent
// is gone comes back to.
func (r *TrashRepository) rootFolderID(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (uuid.UUID, error) {
	id, err := sqlc.New(tx).GetRootFolderID(ctx, projectID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("failed to find project root folder: %w", err)
	}
	return id, nil
}

// freeFileName returns name, or the first numbered variant of it that no live
// file or folder in the folder is using.
func (r *TrashRepository) freeFileName(ctx context.Context, tx pgx.Tx, folderID uuid.UUID, name string) (string, error) {
	queries := sqlc.New(tx)
	taken, err := queries.IsEntryNameTaken(ctx, sqlc.IsEntryNameTakenParams{FolderID: folderID, EntryName: name})
	if err != nil {
		return "", fmt.Errorf("failed to check restored name: %w", err)
	}
	if !taken {
		return name, nil
	}
	return numberedUploadName(ctx, queries, folderID, name)
}

// freeFolderPath returns the name and path a restored folder can take under
// its parent without colliding with a live file or folder.
func (r *TrashRepository) freeFolderPath(ctx context.Context, tx pgx.Tx, parentID uuid.UUID, parentPath, name string) (string, string, error) {
	queries := sqlc.New(tx)
	for n := 0; n <= maxRestoreAttempts; n++ {
		candidate := name
		if n > 0 {
			candidate = fmt.Sprintf("%s (%d)", name, n)
		}
		taken, err := queries.IsEntryNameTaken(ctx, sqlc.IsEntryNameTakenParams{FolderID: parentID, EntryName: candidate})
		if err != nil {
			return "", "", fmt.Errorf("failed to check restored name: %w", err)
		}
		if !taken {
			return candidate, path.Join(parentPath, candidate), nil
		}
	}

	return "", "", fmt.Errorf("could not find a free name for %q", name)
}

// maxRestoreAttempts bounds the search for a free name. Somebody restoring the
// hundredth copy of one name has a different problem than this code can solve.
const maxRestoreAttempts = 100
