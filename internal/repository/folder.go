package repository

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

type FolderRepository struct {
	db *DB
}

func NewFolderRepository(db *DB) *FolderRepository {
	return &FolderRepository{db: db}
}

// Create inserts a folder, deriving its path from its parent's.
//
// Deriving and inserting happen in one transaction, under the same per-project
// lock Relocate takes, because they are two halves of one decision. Read
// outside a transaction, the parent's path could be stale by the time the row
// landed: a relocation of /a to /b could commit in between, and the insert
// still went in with parent_id pointing at /b and a path under /a. Share
// containment is decided by path prefixes, so that folder was reachable through
// a share of a subtree it had already been moved out of.
func (r *FolderRepository) Create(ctx context.Context, folder *model.Folder) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin folder create: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, folder.ProjectID,
	); err != nil {
		return fmt.Errorf("failed to lock project for create: %w", err)
	}

	if folder.ParentID != nil {
		// FOR UPDATE as well as the advisory lock: the lock serializes this
		// against a relocation, and the row lock means the path this folder is
		// built from cannot move between being read and being used.
		var parentPath string
		if err := tx.QueryRow(ctx,
			`SELECT path FROM folders WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, *folder.ParentID,
		).Scan(&parentPath); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("parent folder not found")
			}
			return fmt.Errorf("failed to get parent folder: %w", err)
		}
		folder.Path = path.Join(parentPath, folder.Name)
	} else {
		folder.Path = "/" + folder.Name
	}

	if folder.ID == uuid.Nil {
		folder.ID = NewUUID()
	}

	result, err := r.db.Queries.WithTx(tx).CreateFolder(ctx, sqlc.CreateFolderParams{
		ID:             folder.ID,
		ProjectID:      folder.ProjectID,
		ParentID:       database.UUIDToNullable(folder.ParentID),
		Name:           folder.Name,
		Path:           folder.Path,
		DefaultTtlDays: database.IntPtrToInt32(folder.DefaultTTLDays),
		CreatedBy:      folder.CreatedBy,
	})
	if err != nil {
		return fmt.Errorf("failed to create folder: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit folder create: %w", err)
	}

	folder.CreatedAt = database.TimestamptzToTime(result.CreatedAt)
	folder.UpdatedAt = database.TimestamptzToTime(result.UpdatedAt)
	return nil
}

func (r *FolderRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Folder, error) {
	result, err := r.db.Queries.GetFolderByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get folder: %w", err)
	}
	return database.FolderToModel(result), nil
}

func (r *FolderRepository) GetRootFolder(ctx context.Context, projectID, createdBy uuid.UUID) (*model.Folder, error) {
	getRoot := func() (*model.Folder, error) {
		result, err := r.db.Queries.GetRootFolderByName(ctx, sqlc.GetRootFolderByNameParams{
			ProjectID: projectID,
			Name:      "",
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return nil, err
		}
		return database.FolderToModel(result), nil
	}

	root, err := getRoot()
	if err != nil {
		return nil, fmt.Errorf("failed to get root folder: %w", err)
	}
	if root != nil {
		return root, nil
	}

	folder := model.Folder{
		ID:        NewUUID(),
		ProjectID: projectID,
		ParentID:  nil,
		Name:      "",
		Path:      "/",
		CreatedBy: createdBy,
	}

	insertResult, err := r.db.Queries.CreateFolder(ctx, sqlc.CreateFolderParams{
		ID:        folder.ID,
		ProjectID: folder.ProjectID,
		ParentID:  pgtype.UUID{Valid: false},
		Name:      "",
		Path:      "/",
		CreatedBy: folder.CreatedBy,
	})
	if err != nil {
		if isUniqueViolation(err) {
			root, selectErr := getRoot()
			if selectErr == nil && root != nil {
				return root, nil
			}
			if selectErr != nil {
				return nil, fmt.Errorf("failed to reselect root folder after concurrent create: %w", selectErr)
			}
			return nil, fmt.Errorf("root folder disappeared after concurrent create")
		}
		return nil, fmt.Errorf("failed to create root folder: %w", err)
	}

	folder.CreatedAt = database.TimestamptzToTime(insertResult.CreatedAt)
	folder.UpdatedAt = database.TimestamptzToTime(insertResult.UpdatedAt)
	return &folder, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (r *FolderRepository) ListByParent(ctx context.Context, projectID uuid.UUID, parentID *uuid.UUID) ([]*model.Folder, error) {
	if parentID == nil {
		query := `
			SELECT id, project_id, parent_id, name, path, default_ttl_days, created_by, created_at, updated_at
			FROM folders
			WHERE project_id = $1 AND parent_id IS NULL AND name != '' AND deleted_at IS NULL
			ORDER BY name`
		rows, err := r.db.Pool.Query(ctx, query, projectID)
		if err != nil {
			return nil, fmt.Errorf("failed to list folders: %w", err)
		}
		defer rows.Close()
		return scanFolders(rows)
	}

	results, err := r.db.Queries.ListFoldersByParent(ctx, sqlc.ListFoldersByParentParams{
		ProjectID: projectID,
		ParentID:  database.UUIDToNullable(parentID),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list folders: %w", err)
	}
	return database.FoldersToModels(results), nil
}

func scanFolders(rows pgx.Rows) ([]*model.Folder, error) {
	var folders []*model.Folder
	for rows.Next() {
		var folder model.Folder
		err := rows.Scan(
			&folder.ID, &folder.ProjectID, &folder.ParentID, &folder.Name,
			&folder.Path, &folder.DefaultTTLDays, &folder.CreatedBy, &folder.CreatedAt, &folder.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan folder: %w", err)
		}
		folders = append(folders, &folder)
	}
	return folders, nil
}

func (r *FolderRepository) Search(ctx context.Context, projectID uuid.UUID, query string, folderID *uuid.UUID, limit, offset int) ([]*model.Folder, int, error) {
	searchPattern := "%" + escapeLike(query) + "%"

	var countQuery string
	var listQuery string
	var args []interface{}

	if folderID != nil {
		var folderPath string
		err := r.db.Pool.QueryRow(ctx, `
			SELECT path
			FROM folders
			WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL`, *folderID, projectID).Scan(&folderPath)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return []*model.Folder{}, 0, nil
			}
			return nil, 0, fmt.Errorf("failed to get folder search scope: %w", err)
		}
		pathPattern := escapeLike(folderPath) + "/%"
		if folderPath == "/" {
			pathPattern = "/%"
		}

		countQuery = `
			SELECT COUNT(id)
			FROM folders
			WHERE project_id = $1 AND name != '' AND name ILIKE $2 AND deleted_at IS NULL
				AND (path = $3 OR path LIKE $4 ESCAPE '\')`
		args = []interface{}{projectID, searchPattern, folderPath, pathPattern}

		listQuery = `
			SELECT id, project_id, parent_id, name, path, default_ttl_days, created_by, created_at, updated_at
			FROM folders
			WHERE project_id = $1 AND name != '' AND name ILIKE $2 AND deleted_at IS NULL
				AND (path = $3 OR path LIKE $4 ESCAPE '\')
			ORDER BY name
			LIMIT $5 OFFSET $6`
		args = append(args, limit, offset)
	} else {
		countQuery = `
			SELECT COUNT(id)
			FROM folders
			WHERE project_id = $1 AND name != '' AND name ILIKE $2 AND deleted_at IS NULL`
		args = []interface{}{projectID, searchPattern}

		listQuery = `
			SELECT id, project_id, parent_id, name, path, default_ttl_days, created_by, created_at, updated_at
			FROM folders
			WHERE project_id = $1 AND name != '' AND name ILIKE $2 AND deleted_at IS NULL
			ORDER BY name
			LIMIT $3 OFFSET $4`
		args = append(args, limit, offset)
	}

	var total int
	if folderID != nil {
		err := r.db.Pool.QueryRow(ctx, countQuery, args[:4]...).Scan(&total)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to count folder search results: %w", err)
		}
	} else {
		err := r.db.Pool.QueryRow(ctx, countQuery, projectID, searchPattern).Scan(&total)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to count folder search results: %w", err)
		}
	}

	rows, err := r.db.Pool.Query(ctx, listQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to search folders: %w", err)
	}
	defer rows.Close()

	folders, err := scanFolders(rows)
	if err != nil {
		return nil, 0, err
	}

	return folders, total, nil
}

func (r *FolderRepository) GetByPath(ctx context.Context, projectID uuid.UUID, folderPath string) (*model.Folder, error) {
	result, err := r.db.Queries.GetFolderByPath(ctx, sqlc.GetFolderByPathParams{
		ProjectID: projectID,
		Path:      folderPath,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get folder by path: %w", err)
	}
	return database.FolderToModel(result), nil
}

func (r *FolderRepository) GetInheritedTTL(ctx context.Context, folderID uuid.UUID) (*int, error) {
	result, err := r.db.Queries.GetInheritedTTL(ctx, folderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get inherited TTL: %w", err)
	}
	return database.Int32PtrToInt(result), nil
}

type FolderTreeNode struct {
	*model.Folder
	Children []*FolderTreeNode `json:"children,omitempty"`
}

func (r *FolderRepository) GetFolderTree(ctx context.Context, projectID uuid.UUID, rootID *uuid.UUID, maxDepth int) ([]*FolderTreeNode, error) {
	if maxDepth <= 0 {
		return nil, nil
	}

	query := `
		WITH RECURSIVE folder_tree AS (
			SELECT id, project_id, parent_id, name, path, default_ttl_days, created_at, updated_at, 1 as depth
			FROM folders
			WHERE project_id = $1 AND ($2::uuid IS NULL AND parent_id IS NULL OR parent_id = $2) AND deleted_at IS NULL
			UNION ALL
			SELECT f.id, f.project_id, f.parent_id, f.name, f.path, f.default_ttl_days, f.created_at, f.updated_at, ft.depth + 1
			FROM folders f
			INNER JOIN folder_tree ft ON f.parent_id = ft.id
			WHERE f.project_id = $1 AND ft.depth < $3 AND f.deleted_at IS NULL
		)
		SELECT id, project_id, parent_id, name, path, default_ttl_days, created_at, updated_at
		FROM folder_tree`

	rows, err := r.db.Pool.Query(ctx, query, projectID, rootID, maxDepth)
	if err != nil {
		return nil, fmt.Errorf("failed to get folder tree: %w", err)
	}
	defer rows.Close()

	foldersByID := make(map[uuid.UUID]*FolderTreeNode)
	var allFolders []*FolderTreeNode

	for rows.Next() {
		var f model.Folder
		if err := rows.Scan(&f.ID, &f.ProjectID, &f.ParentID, &f.Name, &f.Path, &f.DefaultTTLDays, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan folder: %w", err)
		}
		node := &FolderTreeNode{Folder: &f}
		foldersByID[f.ID] = node
		allFolders = append(allFolders, node)
	}

	var roots []*FolderTreeNode
	for _, node := range allFolders {
		if node.ParentID == nil || (rootID != nil && *node.ParentID == *rootID) {
			roots = append(roots, node)
		} else if parent, ok := foldersByID[*node.ParentID]; ok {
			parent.Children = append(parent.Children, node)
		}
	}

	return roots, nil
}

// GetAncestorIDs returns folder IDs for all ancestor paths of the given folder.
// The returned slice is ordered from root to the folder's parent (not including the folder itself).
func (r *FolderRepository) GetAncestorIDs(ctx context.Context, projectID uuid.UUID, folderPath string) ([]uuid.UUID, error) {
	if folderPath == "/" || folderPath == "" {
		return nil, nil
	}

	// Split path into parts: "/foo/bar/baz" -> ["foo", "bar", "baz"]
	clean := path.Clean(folderPath)
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) == 0 {
		return nil, nil
	}

	// Build ancestor paths: "/", "/foo", "/foo/bar" (excluding current folder)
	paths := []string{"/"}
	currentPath := ""
	for i := 0; i < len(parts)-1; i++ {
		currentPath += "/" + parts[i]
		paths = append(paths, currentPath)
	}

	query := `
		SELECT id, path FROM folders
		WHERE project_id = $1 AND path = ANY($2) AND deleted_at IS NULL
		ORDER BY path`

	rows, err := r.db.Pool.Query(ctx, query, projectID, paths)
	if err != nil {
		return nil, fmt.Errorf("failed to get ancestor IDs: %w", err)
	}
	defer rows.Close()

	// Build a map of path -> id
	pathToID := make(map[string]uuid.UUID)
	for rows.Next() {
		var id uuid.UUID
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, fmt.Errorf("failed to scan ancestor: %w", err)
		}
		pathToID[p] = id
	}

	// Return IDs in path order
	result := make([]uuid.UUID, 0, len(paths))
	for _, p := range paths {
		if id, ok := pathToID[p]; ok {
			result = append(result, id)
		}
	}

	return result, nil
}

// Relocate renames or moves a folder and rewrites its descendants' paths in
// one transaction.
//
// The new path is derived here, from the destination parent's path and the
// final name, rather than being supplied by the caller. A caller that set
// name and parent but forgot to recompute the path left this function seeing
// no path change at all — so it skipped the descendant rewrite and wrote the
// stale path back, leaving name and path disagreeing. Deriving it removes
// that whole class of mistake.
//
// The folder, its destination parent and its descendants are locked in the
// transaction, so a concurrent rename of an ancestor cannot interleave and
// leave a child pointing at a path its parent no longer has.
// advisoryLockFolderRelocate namespaces the advisory lock every path-writing
// operation takes — relocation and creation both — so it cannot collide with
// any other use of the advisory lock space. The value is arbitrary; only its
// uniqueness matters.
const advisoryLockFolderRelocate = 4271

func (r *FolderRepository) Relocate(ctx context.Context, projectID uuid.UUID, folder *model.Folder) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin folder relocate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize relocations within a project.
	//
	// Row locks alone keep the tree consistent but deadlock readily: renaming a
	// folder locks the folder and its destination parent, then rewrites every
	// descendant, and two renames on the same branch grab those rows in
	// opposite orders. Postgres breaks the cycle by aborting one of them, so
	// concurrent renames failed at random with a 500 that told the user nothing
	// and that retrying was the only answer to.
	//
	// There is no lock ordering to impose instead — the descendant rewrite
	// touches an unbounded set discovered mid-transaction. Renames are rare and
	// already contend on row locks, so taking one lock per project up front
	// costs nothing in practice and removes the cycle entirely. The lock is
	// transaction-scoped, so it is released on commit or rollback without any
	// unlock path to get wrong.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1, hashtext($2::text))`,
		advisoryLockFolderRelocate, projectID,
	); err != nil {
		return fmt.Errorf("failed to lock project for relocate: %w", err)
	}

	// Re-read the folder under a lock: its path may have moved since the
	// handler loaded it, and the rewrite below must start from the truth.
	var oldPath string
	if err := tx.QueryRow(ctx,
		`SELECT path FROM folders WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		folder.ID, projectID,
	).Scan(&oldPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("folder not found")
		}
		return fmt.Errorf("failed to lock folder: %w", err)
	}

	newPath, err := r.derivePath(ctx, tx, projectID, folder)
	if err != nil {
		return err
	}

	// Moving a folder beneath itself would detach the subtree from the tree.
	// Checked here, inside the lock, because an earlier check in the handler
	// can go stale.
	if newPath == oldPath+"/" || strings.HasPrefix(newPath, oldPath+"/") {
		return fmt.Errorf("cannot move a folder into its own descendant")
	}

	var parentID any
	if folder.ParentID != nil {
		parentID = *folder.ParentID
	}

	const updateFolder = `
		UPDATE folders
		SET name = $2, path = $3, parent_id = $4, default_ttl_days = $5, updated_at = NOW()
		WHERE id = $1 AND project_id = $6 AND deleted_at IS NULL
		RETURNING updated_at`

	if err := tx.QueryRow(ctx, updateFolder,
		folder.ID, folder.Name, newPath, parentID, folder.DefaultTTLDays, projectID,
	).Scan(&folder.UpdatedAt); err != nil {
		return fmt.Errorf("failed to update folder: %w", err)
	}

	if newPath != oldPath {
		// Trashed descendants move too — no deleted_at predicate here. A
		// trashed subtree still hangs off this folder by parent_id, and leaving
		// its paths behind would restore it later into a path its parent chain
		// no longer has. The partial unique index only covers live rows, so
		// dragging trashed ones along can never collide.
		const updatePaths = `
			UPDATE folders
			SET path = $3 || SUBSTRING(path FROM LENGTH($2) + 1), updated_at = NOW()
			WHERE project_id = $1 AND path LIKE $4 || '/%'`

		if _, err := tx.Exec(ctx, updatePaths, projectID, oldPath, newPath, escapeLike(oldPath)); err != nil {
			return fmt.Errorf("failed to update descendant paths: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit folder relocate: %w", err)
	}

	folder.Path = newPath

	return nil
}

// derivePath computes where a folder will live, from its destination parent
// and its name. The parent is locked so it cannot move underneath us.
func (r *FolderRepository) derivePath(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, folder *model.Folder) (string, error) {
	if folder.ParentID == nil {
		return "/" + folder.Name, nil
	}

	var parentPath string
	if err := tx.QueryRow(ctx,
		`SELECT path FROM folders WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		*folder.ParentID, projectID,
	).Scan(&parentPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("parent folder not found")
		}
		return "", fmt.Errorf("failed to lock parent folder: %w", err)
	}

	if parentPath == "/" {
		return "/" + folder.Name, nil
	}

	return parentPath + "/" + folder.Name, nil
}
