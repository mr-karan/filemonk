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

	if err := r.db.Queries.WithTx(tx).LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: advisoryLockFolderRelocate, Column2: folder.ProjectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for create: %w", err)
	}

	if folder.ParentID != nil {
		// FOR UPDATE as well as the advisory lock: the lock serializes this
		// against a relocation, and the row lock means the path this folder is
		// built from cannot move between being read and being used.
		var parentPath string
		parentPath, err := r.db.Queries.WithTx(tx).GetParentPathForCreate(ctx, *folder.ParentID)
		if err != nil {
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
		if IsUniqueViolation(err) {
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

// IsUniqueViolation reports whether err is a PostgreSQL unique-constraint violation.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (r *FolderRepository) ListByParent(ctx context.Context, projectID uuid.UUID, parentID *uuid.UUID) ([]*model.Folder, error) {
	if parentID == nil {
		results, err := r.db.Queries.ListRootFolders(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("failed to list folders: %w", err)
		}
		return database.FoldersToModels(results), nil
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

	results, err := r.db.Queries.GetFolderTree(ctx, sqlc.GetFolderTreeParams{RootID: database.UUIDToNullable(rootID), ProjectID: projectID, MaxDepth: int32(maxDepth)})
	if err != nil {
		return nil, fmt.Errorf("failed to get folder tree: %w", err)
	}

	foldersByID := make(map[uuid.UUID]*FolderTreeNode)
	var allFolders []*FolderTreeNode

	for _, row := range results {
		f := model.Folder{ID: row.ID, ProjectID: row.ProjectID, ParentID: database.NullableToUUIDPtr(row.ParentID), Name: row.Name, Path: row.Path, DefaultTTLDays: database.Int32PtrToInt(row.DefaultTtlDays), CreatedAt: database.TimestamptzToTime(row.CreatedAt), UpdatedAt: database.TimestamptzToTime(row.UpdatedAt)}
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

	results, err := r.db.Queries.GetAncestorFolders(ctx, sqlc.GetAncestorFoldersParams{ProjectID: projectID, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("failed to get ancestor IDs: %w", err)
	}

	// Build a map of path -> id
	pathToID := make(map[string]uuid.UUID)
	for _, row := range results {
		pathToID[row.Path] = row.ID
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

// GetAncestorDetails returns the live ancestor folders in root-to-parent
// order, including their names, so page breadcrumbs need one query rather
// than fetching every ancestor separately.
func (r *FolderRepository) GetAncestorDetails(ctx context.Context, projectID uuid.UUID, folderPath string) ([]*model.Folder, error) {
	if folderPath == "/" || folderPath == "" {
		return nil, nil
	}
	clean := path.Clean(folderPath)
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) == 0 {
		return nil, nil
	}
	paths := []string{"/"}
	currentPath := ""
	for i := 0; i < len(parts)-1; i++ {
		currentPath += "/" + parts[i]
		paths = append(paths, currentPath)
	}
	rows, err := r.db.Queries.GetAncestorFolderDetails(ctx, sqlc.GetAncestorFolderDetailsParams{ProjectID: projectID, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("failed to get ancestor folders: %w", err)
	}
	return database.FoldersToModels(rows), nil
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
	if err := r.db.Queries.WithTx(tx).LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: advisoryLockFolderRelocate, Column2: projectID.String()}); err != nil {
		return fmt.Errorf("failed to lock project for relocate: %w", err)
	}

	// Re-read the folder under a lock: its path may have moved since the
	// handler loaded it, and the rewrite below must start from the truth.
	var oldPath string
	oldPath, err = r.db.Queries.WithTx(tx).GetParentPathForUpdate(ctx, sqlc.GetParentPathForUpdateParams{ID: folder.ID, ProjectID: projectID})
	if err != nil {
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

	updatedAt, err := r.db.Queries.WithTx(tx).UpdateFolderPath(ctx, sqlc.UpdateFolderPathParams{ID: folder.ID, Name: folder.Name, Path: newPath, ParentID: database.UUIDToNullable(folder.ParentID), DefaultTtlDays: database.IntPtrToInt32(folder.DefaultTTLDays), ProjectID: projectID})
	if err != nil {
		return fmt.Errorf("failed to update folder: %w", err)
	}

	if newPath != oldPath {
		// Trashed descendants move too — no deleted_at predicate here. A
		// trashed subtree still hangs off this folder by parent_id, and leaving
		// its paths behind would restore it later into a path its parent chain
		// no longer has. The partial unique index only covers live rows, so
		// dragging trashed ones along can never collide.
		if err := r.db.Queries.WithTx(tx).UpdateDescendantFolderPaths(ctx, sqlc.UpdateDescendantFolderPathsParams{NewPath: newPath, OldPath: oldPath, ProjectID: projectID, OldPathEscaped: escapeLike(oldPath)}); err != nil {
			return fmt.Errorf("failed to update descendant paths: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit folder relocate: %w", err)
	}

	folder.Path = newPath
	folder.UpdatedAt = database.TimestamptzToTime(updatedAt)

	return nil
}

// ErrFolderMoved means the folder is no longer where the caller last saw it.
//
// Callers that authorized against a path must pass that path to RenameWithin.
// Permission is decided outside the transaction, so without this the window
// between the check and the write is exploitable: a caller whose authority
// stops at a subtree could hold a request open, wait for the folder to be
// moved out of that subtree, and then complete the write.
var ErrFolderMoved = errors.New("folder has moved since it was loaded")

// RenameWithin changes a folder's name and nothing else.
//
// Everything it needs it reads inside the transaction, under the same lock
// Relocate takes. Relocate is the general mover and writes back the parent and
// retention its caller loaded beforehand, which silently reverts a concurrent
// move or retention edit. A rename has no business doing either, so this keeps
// the current parent and derives the new path from it.
//
// expectedPath is the path the caller authorized against. The rename applies
// only if the folder is still there, and returns ErrFolderMoved if it is not.
func (r *FolderRepository) RenameWithin(ctx context.Context, projectID, folderID uuid.UUID, newName, expectedPath string) (string, time.Time, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to begin folder rename: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := r.db.Queries.WithTx(tx).LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: advisoryLockFolderRelocate, Column2: projectID.String()}); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to lock project for rename: %w", err)
	}

	current, err := r.db.Queries.WithTx(tx).GetFolderForRenameForUpdate(ctx, sqlc.GetFolderForRenameForUpdateParams{ID: folderID, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", time.Time{}, fmt.Errorf("folder not found")
		}
		return "", time.Time{}, fmt.Errorf("failed to lock folder for rename: %w", err)
	}
	if current.Path != expectedPath {
		return "", time.Time{}, ErrFolderMoved
	}

	newPath, err := r.derivePath(ctx, tx, projectID, &model.Folder{ParentID: database.NullableToUUIDPtr(current.ParentID), Name: newName})
	if err != nil {
		return "", time.Time{}, err
	}

	updatedAt, err := r.db.Queries.WithTx(tx).RenameFolderInPlace(ctx, sqlc.RenameFolderInPlaceParams{ID: folderID, Name: newName, Path: newPath, ProjectID: projectID})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to rename folder: %w", err)
	}

	if newPath != current.Path {
		// Trashed descendants move too, for the reason Relocate gives.
		if err := r.db.Queries.WithTx(tx).UpdateDescendantFolderPaths(ctx, sqlc.UpdateDescendantFolderPathsParams{NewPath: newPath, OldPath: current.Path, ProjectID: projectID, OldPathEscaped: escapeLike(current.Path)}); err != nil {
			return "", time.Time{}, fmt.Errorf("failed to update descendant paths: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to commit folder rename: %w", err)
	}

	return newPath, database.TimestamptzToTime(updatedAt), nil
}

// derivePath computes where a folder will live, from its destination parent
// and its name. The parent is locked so it cannot move underneath us.
func (r *FolderRepository) derivePath(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, folder *model.Folder) (string, error) {
	if folder.ParentID == nil {
		return "/" + folder.Name, nil
	}

	parentPath, err := r.db.Queries.WithTx(tx).GetParentPathForUpdate(ctx, sqlc.GetParentPathForUpdateParams{ID: *folder.ParentID, ProjectID: projectID})
	if err != nil {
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
