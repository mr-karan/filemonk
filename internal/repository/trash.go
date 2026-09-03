package repository

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

// listRootEntries is the trash listing, and the shape the retention sweep
// reuses.
//
// Only "roots" are listed: a file whose folder went to the trash in the same
// act is not its own entry, or deleting one folder would fill the page with a
// thousand rows the user thinks of as one thing. Sharing an exact deleted_at
// with the parent is what "in the same act" means — the folder delete stamps
// its whole subtree in one transaction, and NOW() is the transaction's clock,
// so every row it touches carries the identical instant. Something deleted on
// its own earlier keeps its own stamp and stays a separate entry.
const listRootEntries = `
	SELECT 'folder' AS kind, fo.id, fo.name,
	       fo.path AS original_path, 0::bigint AS size_bytes,
	       u.name AS deleted_by_name, fo.deleted_at
	FROM folders fo
	LEFT JOIN users u ON u.id = fo.deleted_by
	WHERE fo.project_id = $1
	  AND fo.deleted_at IS NOT NULL
	  AND NOT EXISTS (
	      SELECT 1 FROM folders p
	      WHERE p.id = fo.parent_id AND p.deleted_at = fo.deleted_at
	  )
	UNION ALL
	SELECT 'file' AS kind, f.id, f.name,
	       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
	       f.size_bytes,
	       u.name, f.deleted_at
	FROM files f
	JOIN folders fo ON fo.id = f.folder_id
	LEFT JOIN users u ON u.id = f.deleted_by
	WHERE fo.project_id = $1
	  AND f.deleted_at IS NOT NULL
	  AND NOT EXISTS (
	      SELECT 1 FROM folders p
	      WHERE p.id = f.folder_id AND p.deleted_at = f.deleted_at
	  )`

// TrashListLimit caps how much of a project's trash one page shows. Past this
// the answer is retention, not scrolling.
//
// It lives here, with the query it bounds, because the API and the rendered
// page each had their own copy of the number and a comment saying it matched
// the other one — which is the comment you write when nothing enforces it.
const TrashListLimit = 500

// List returns what a project's trash holds, newest first.
func (r *TrashRepository) List(ctx context.Context, projectID uuid.UUID, limit int) ([]*TrashEntry, error) {
	rows, err := r.db.Pool.Query(ctx, listRootEntries+`
		ORDER BY deleted_at DESC
		LIMIT $2`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list trash: %w", err)
	}
	defer rows.Close()

	var entries []*TrashEntry
	for rows.Next() {
		var e TrashEntry
		if err := rows.Scan(&e.Kind, &e.ID, &e.Name, &e.OriginalPath, &e.SizeBytes, &e.DeletedByName, &e.DeletedAt); err != nil {
			return nil, fmt.Errorf("failed to scan trash entry: %w", err)
		}
		entries = append(entries, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read trash: %w", err)
	}

	return entries, nil
}

// Get resolves one id in a project's trash, telling the caller which table it
// came from. Returns ErrTrashEntryNotFound when the id names nothing trashed
// here — including when it names a live row, which a restore must not touch.
func (r *TrashRepository) Get(ctx context.Context, projectID, id uuid.UUID) (*TrashEntry, error) {
	const q = `
		SELECT 'folder' AS kind, fo.id, fo.name, fo.path, 0::bigint,
		       u.name, fo.deleted_at
		FROM folders fo
		LEFT JOIN users u ON u.id = fo.deleted_by
		WHERE fo.id = $2 AND fo.project_id = $1 AND fo.deleted_at IS NOT NULL
		UNION ALL
		SELECT 'file', f.id, f.name,
		       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
		       f.size_bytes, u.name, f.deleted_at
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		LEFT JOIN users u ON u.id = f.deleted_by
		WHERE f.id = $2 AND fo.project_id = $1 AND f.deleted_at IS NOT NULL`

	var e TrashEntry
	err := r.db.Pool.QueryRow(ctx, q, projectID, id).Scan(
		&e.Kind, &e.ID, &e.Name, &e.OriginalPath, &e.SizeBytes, &e.DeletedByName, &e.DeletedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to get trash entry: %w", err)
	}

	return &e, nil
}

// TrashFile stamps one file. The object it points at is left alone: that is
// the whole point, and purge is the only thing that touches storage.
func (r *TrashRepository) TrashFile(ctx context.Context, projectID, fileID, userID uuid.UUID) error {
	const q = `
		UPDATE files f
		SET deleted_at = NOW(), deleted_by = $3, updated_at = NOW()
		FROM folders fo
		WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
		  AND f.deleted_at IS NULL`

	tag, err := r.db.Pool.Exec(ctx, q, fileID, projectID, userID)
	if err != nil {
		return fmt.Errorf("failed to trash file: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTrashEntryNotFound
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
func checkRestoreFitsQuota(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, incoming int64) error {
	if incoming <= 0 {
		return nil
	}

	var quota *int64
	if err := tx.QueryRow(ctx, projectQuotaForUpdateSQL, projectID).Scan(&quota); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project not found")
		}
		return fmt.Errorf("failed to lock project for restore: %w", err)
	}
	if quota == nil {
		return nil
	}

	var used int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(f.size_bytes), 0)
		FROM files f
		JOIN folders fo ON f.folder_id = fo.id
		WHERE fo.project_id = $1 AND f.deleted_at IS NULL`, projectID,
	).Scan(&used); err != nil {
		return fmt.Errorf("failed to read storage used: %w", err)
	}

	if used+incoming > *quota {
		return ErrQuotaExceeded
	}

	return nil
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
func (r *TrashRepository) TrashExpired(ctx context.Context, limit int) (int, error) {
	const q = `
		UPDATE files
		SET deleted_at = NOW(), updated_at = NOW()
		WHERE id IN (
			SELECT f.id
			FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			WHERE f.expires_at IS NOT NULL
			  AND f.expires_at <= NOW()
			  AND f.deleted_at IS NULL
			  AND fo.deleted_at IS NULL
			ORDER BY f.expires_at
			LIMIT $1
		)`

	tag, err := r.db.Pool.Exec(ctx, q, limit)
	if err != nil {
		return 0, fmt.Errorf("failed to trash expired files: %w", err)
	}

	return int(tag.RowsAffected()), nil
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
func (r *TrashRepository) TrashFolder(ctx context.Context, projectID, folderID, userID uuid.UUID) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin folder trash: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, projectID,
	); err != nil {
		return fmt.Errorf("failed to lock project for trash: %w", err)
	}

	var folderPath string
	if err := tx.QueryRow(ctx,
		`SELECT path FROM folders
		 WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL
		 FOR UPDATE`,
		folderID, projectID,
	).Scan(&folderPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTrashEntryNotFound
		}
		return fmt.Errorf("failed to lock folder for trash: %w", err)
	}

	if folderPath == "/" {
		return ErrCannotTrashRoot
	}

	const stampFolders = subtreeCTE + `
		UPDATE folders
		SET deleted_at = NOW(), deleted_by = $2, updated_at = NOW()
		WHERE id IN (SELECT id FROM subtree) AND deleted_at IS NULL`

	if _, err := tx.Exec(ctx, stampFolders, folderID, userID); err != nil {
		return fmt.Errorf("failed to trash folder subtree: %w", err)
	}

	// Rows already in the trash keep their earlier stamp, so something deleted
	// on its own last week stays its own trash entry rather than being
	// absorbed into today's delete.
	const stampFiles = subtreeCTE + `
		UPDATE files
		SET deleted_at = NOW(), deleted_by = $2, updated_at = NOW()
		WHERE folder_id IN (SELECT id FROM subtree) AND deleted_at IS NULL`

	if _, err := tx.Exec(ctx, stampFiles, folderID, userID); err != nil {
		return fmt.Errorf("failed to trash folder contents: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit folder trash: %w", err)
	}

	return nil
}

// subtreeCTE collects a folder and its descendants by walking parent_id.
//
// Not by path prefix: while a folder sits in the trash the live tree is free
// to grow a new folder at the very path it used to have, and a prefix match
// would sweep that live subtree — and its objects — into the same operation.
// parent_id cannot lie about ancestry.
const subtreeCTE = `
	WITH RECURSIVE subtree AS (
		SELECT id FROM folders WHERE id = $1
		UNION ALL
		SELECT f.id FROM folders f JOIN subtree s ON f.parent_id = s.id
	)
	`

// RestoreFile puts a file back, and reports the name it came back under.
func (r *TrashRepository) RestoreFile(ctx context.Context, projectID, fileID uuid.UUID) (string, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to begin file restore: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, projectID,
	); err != nil {
		return "", fmt.Errorf("failed to lock project for restore: %w", err)
	}

	var (
		name          string
		folderID      uuid.UUID
		folderDeleted bool
		sizeBytes     int64
	)
	err = tx.QueryRow(ctx, `
		SELECT f.name, f.folder_id, fo.deleted_at IS NOT NULL, f.size_bytes
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE f.id = $1 AND fo.project_id = $2 AND f.deleted_at IS NOT NULL
		FOR UPDATE OF f`, fileID, projectID).Scan(&name, &folderID, &folderDeleted, &sizeBytes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed file: %w", err)
	}

	if err := checkRestoreFitsQuota(ctx, tx, projectID, sizeBytes); err != nil {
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
	if _, err := tx.Exec(ctx, `
		UPDATE files
		SET deleted_at = NULL, deleted_by = NULL, folder_id = $2, name = $3,
		    expires_at = CASE WHEN expires_at <= NOW() THEN NULL ELSE expires_at END,
		    updated_at = NOW()
		WHERE id = $1`, fileID, folderID, name); err != nil {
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
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, projectID,
	); err != nil {
		return "", fmt.Errorf("failed to lock project for restore: %w", err)
	}

	var (
		name          string
		oldPath       string
		deletedAt     time.Time
		parentID      *uuid.UUID
		parentDeleted bool
	)
	err = tx.QueryRow(ctx, `
		SELECT fo.name, fo.path, fo.deleted_at, fo.parent_id, p.deleted_at IS NOT NULL
		FROM folders fo
		LEFT JOIN folders p ON p.id = fo.parent_id
		WHERE fo.id = $1 AND fo.project_id = $2 AND fo.deleted_at IS NOT NULL
		FOR UPDATE OF fo`, folderID, projectID).Scan(&name, &oldPath, &deletedAt, &parentID, &parentDeleted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrTrashEntryNotFound
		}
		return "", fmt.Errorf("failed to load trashed folder: %w", err)
	}

	// Everything the restore would bring back, which is what the quota has to
	// account for. Only rows trashed in the same act come back; a file trashed
	// separately stays its own entry and is not restored here.
	var incoming int64
	if err := tx.QueryRow(ctx, subtreeCTE+`
		SELECT COALESCE(SUM(f.size_bytes), 0)
		FROM files f
		WHERE f.folder_id IN (SELECT id FROM subtree) AND f.deleted_at = $2`,
		folderID, deletedAt,
	).Scan(&incoming); err != nil {
		return "", fmt.Errorf("failed to size the restore: %w", err)
	}

	if err := checkRestoreFitsQuota(ctx, tx, projectID, incoming); err != nil {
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
	if err := tx.QueryRow(ctx,
		`SELECT path FROM folders WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		*parentID,
	).Scan(&parentPath); err != nil {
		return "", fmt.Errorf("failed to lock restore parent: %w", err)
	}

	name, newPath, err := r.freeFolderPath(ctx, tx, projectID, parentPath, name)
	if err != nil {
		return "", err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE folders
		SET deleted_at = NULL, deleted_by = NULL,
		    parent_id = $2, name = $3, path = $4, updated_at = NOW()
		WHERE id = $1`, folderID, *parentID, name, newPath); err != nil {
		return "", fmt.Errorf("failed to restore folder: %w", err)
	}

	// Descendants' paths move whether or not they are coming back with it: a
	// row still in the trash beneath this folder has to keep describing where
	// it actually sits, or restoring it later would put it somewhere its
	// parent chain never was.
	if newPath != oldPath {
		const movePaths = subtreeCTE + `
			UPDATE folders
			SET path = $2 || SUBSTRING(path FROM LENGTH($3) + 1), updated_at = NOW()
			WHERE id IN (SELECT id FROM subtree) AND id <> $1`

		if _, err := tx.Exec(ctx, movePaths, folderID, newPath, oldPath); err != nil {
			return "", fmt.Errorf("failed to move restored subtree: %w", err)
		}
	}

	// Only what went into the trash in the same act comes back out of it.
	const clearFolders = subtreeCTE + `
		UPDATE folders
		SET deleted_at = NULL, deleted_by = NULL, updated_at = NOW()
		WHERE id IN (SELECT id FROM subtree) AND deleted_at = $2`

	if _, err := tx.Exec(ctx, clearFolders, folderID, deletedAt); err != nil {
		return "", fmt.Errorf("failed to restore subtree: %w", err)
	}

	const clearFiles = subtreeCTE + `
		UPDATE files
		SET deleted_at = NULL, deleted_by = NULL, updated_at = NOW()
		WHERE folder_id IN (SELECT id FROM subtree) AND deleted_at = $2`

	if _, err := tx.Exec(ctx, clearFiles, folderID, deletedAt); err != nil {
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

// PurgeFile removes the row and hands back the key of the object that now has
// nothing pointing at it. The caller deletes the object; doing it here would
// mean deleting bytes for a transaction that might still roll back.
func (r *TrashRepository) PurgeFile(ctx context.Context, projectID, fileID uuid.UUID) (string, error) {
	const q = `
		DELETE FROM files f
		USING folders fo
		WHERE f.id = $1 AND fo.id = f.folder_id AND fo.project_id = $2
		  AND f.deleted_at IS NOT NULL
		RETURNING f.storage_key`

	var key string
	if err := r.db.Pool.QueryRow(ctx, q, fileID, projectID).Scan(&key); err != nil {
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

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, projectID,
	); err != nil {
		return nil, fmt.Errorf("failed to lock project for purge: %w", err)
	}

	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT TRUE FROM folders
		 WHERE id = $1 AND project_id = $2 AND deleted_at IS NOT NULL
		 FOR UPDATE`, folderID, projectID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTrashEntryNotFound
		}
		return nil, fmt.Errorf("failed to lock folder for purge: %w", err)
	}

	const collectKeys = subtreeCTE + `
		SELECT storage_key FROM files WHERE folder_id IN (SELECT id FROM subtree)`

	rows, err := tx.Query(ctx, collectKeys, folderID)
	if err != nil {
		return nil, fmt.Errorf("failed to list purged objects: %w", err)
	}

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, fmt.Errorf("failed to scan storage key: %w", err)
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read purged objects: %w", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM folders WHERE id = $1`, folderID); err != nil {
		return nil, fmt.Errorf("failed to purge folder: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit folder purge: %w", err)
	}

	return keys, nil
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
func (r *TrashRepository) ListExpired(ctx context.Context, cutoff time.Time, limit int) ([]*ExpiredTrashEntry, error) {
	const q = `
		SELECT 'folder' AS kind, fo.id, fo.name, fo.path, fo.deleted_at,
		       p.id, p.storage_backend
		FROM folders fo
		JOIN projects p ON p.id = fo.project_id
		WHERE fo.deleted_at IS NOT NULL AND fo.deleted_at <= $1
		  AND NOT EXISTS (
		      SELECT 1 FROM folders pa
		      WHERE pa.id = fo.parent_id AND pa.deleted_at = fo.deleted_at
		  )
		UNION ALL
		SELECT 'file', f.id, f.name,
		       CASE WHEN fo.path = '/' THEN '/' || f.name ELSE fo.path || '/' || f.name END,
		       f.deleted_at, p.id, p.storage_backend
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		JOIN projects p ON p.id = fo.project_id
		WHERE f.deleted_at IS NOT NULL AND f.deleted_at <= $1
		  AND NOT EXISTS (
		      SELECT 1 FROM folders pa
		      WHERE pa.id = f.folder_id AND pa.deleted_at = f.deleted_at
		  )
		ORDER BY deleted_at
		LIMIT $2`

	rows, err := r.db.Pool.Query(ctx, q, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list expired trash: %w", err)
	}
	defer rows.Close()

	var entries []*ExpiredTrashEntry
	for rows.Next() {
		var e ExpiredTrashEntry
		if err := rows.Scan(&e.Kind, &e.ID, &e.Name, &e.OriginalPath, &e.DeletedAt, &e.ProjectID, &e.Backend); err != nil {
			return nil, fmt.Errorf("failed to scan expired trash entry: %w", err)
		}
		entries = append(entries, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read expired trash: %w", err)
	}

	return entries, nil
}

// rootFolderID finds the project's root, which is where anything whose parent
// is gone comes back to.
func (r *TrashRepository) rootFolderID(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM folders WHERE project_id = $1 AND path = '/' AND deleted_at IS NULL`,
		projectID,
	).Scan(&id); err != nil {
		return uuid.Nil, fmt.Errorf("failed to find project root folder: %w", err)
	}
	return id, nil
}

// freeFileName returns name, or the first suffixed variant of it that no live
// file in the folder is using.
func (r *TrashRepository) freeFileName(ctx context.Context, tx pgx.Tx, folderID uuid.UUID, name string) (string, error) {
	const taken = `SELECT TRUE FROM files WHERE folder_id = $1 AND name = $2 AND deleted_at IS NULL`

	for n := 1; n <= maxRestoreAttempts; n++ {
		candidate := suffixed(name, n, true)

		var exists bool
		err := tx.QueryRow(ctx, taken, folderID, candidate).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("failed to check restored name: %w", err)
		}
	}

	return "", fmt.Errorf("could not find a free name for %q", name)
}

// freeFolderPath returns the name and path a restored folder can take under
// parentPath without colliding with a live folder.
func (r *TrashRepository) freeFolderPath(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, parentPath, name string) (string, string, error) {
	const taken = `SELECT TRUE FROM folders WHERE project_id = $1 AND path = $2 AND deleted_at IS NULL`

	for n := 1; n <= maxRestoreAttempts; n++ {
		candidate := suffixed(name, n, false)
		candidatePath := path.Join(parentPath, candidate)

		var exists bool
		err := tx.QueryRow(ctx, taken, projectID, candidatePath).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return candidate, candidatePath, nil
		}
		if err != nil {
			return "", "", fmt.Errorf("failed to check restored path: %w", err)
		}
	}

	return "", "", fmt.Errorf("could not find a free name for %q", name)
}

// maxRestoreAttempts bounds the search for a free name. Somebody restoring the
// hundredth copy of one name has a different problem than this code can solve.
const maxRestoreAttempts = 100

// suffixed returns the nth candidate name: the name itself for n = 1, then
// "name (2)", "name (3)"… For a file the counter goes before the extension, so
// "report.pdf" becomes "report (2).pdf" and still opens in the same
// application.
func suffixed(name string, n int, isFile bool) string {
	if n <= 1 {
		return name
	}

	stem, ext := name, ""
	if isFile {
		if i := strings.LastIndex(name, "."); i > 0 {
			stem, ext = name[:i], name[i:]
		}
	}

	return fmt.Sprintf("%s (%d)%s", stem, n, ext)
}
