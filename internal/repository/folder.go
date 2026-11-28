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
	return r.create(ctx, folder, nil)
}

// CreateWithin is Create for a caller whose authority over the destination
// depends on where that destination sits.
//
// check runs against the parent, read under the same lock the create takes, so
// a parent moved out of the caller's reach after the request arrived cannot
// still receive the new folder. Creating is a write to the parent as much as a
// rename is a write to the folder itself.
func (r *FolderRepository) CreateWithin(ctx context.Context, folder *model.Folder, check FolderMutationCheck) error {
	return r.create(ctx, folder, check)
}

func (r *FolderRepository) create(ctx context.Context, folder *model.Folder, check FolderMutationCheck) error {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin folder create: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := r.db.Queries.WithTx(tx).LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: folder.ProjectID.String()}); err != nil {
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

		if check != nil {
			snapshot := FolderSnapshot{ID: *folder.ParentID, ProjectID: folder.ProjectID, Path: parentPath}
			if err := check(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
				return err
			}
		}

		folder.Path = path.Join(parentPath, folder.Name)
	} else {
		if check != nil {
			return fmt.Errorf("a checked create needs a parent folder")
		}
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

// AdvisoryLockFolderMutation namespaces the advisory lock every path-writing
// operation takes — relocation, creation and trashing alike — so it cannot
// collide with any other use of the advisory lock space. The value is
// arbitrary; only its uniqueness matters.
//
// It is exported because it is part of the concurrency contract, not an
// implementation detail: anything that wants to serialize against a folder
// mutation, a test holding the lock to force an interleaving included, has to
// name the same domain, and a second copy of the number would drift.
const AdvisoryLockFolderMutation = 4271

var (
	ErrEntryNotFound      = errors.New("entry not found")
	ErrInvalidEntryParent = errors.New("destination folder not found")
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

func (r *FolderRepository) Relocate(ctx context.Context, projectID uuid.UUID, folder *model.Folder) error {
	current, err := r.UpdateWithin(ctx, projectID, folder.ID, FolderChanges{
		Name: &folder.Name, ParentID: folder.ParentID, setParent: true,
		DefaultTTLDays: folder.DefaultTTLDays, ClearTTL: folder.DefaultTTLDays == nil,
	}, nil)
	if err != nil {
		return err
	}
	*folder = *current
	return nil
}

func (r *FolderRepository) RenameWithin(ctx context.Context, projectID, folderID uuid.UUID, newName string, check FolderMutationCheck) (string, time.Time, error) {
	folder, err := r.UpdateWithin(ctx, projectID, folderID, FolderChanges{Name: &newName}, check)
	if err != nil {
		return "", time.Time{}, err
	}
	return folder.Path, folder.UpdatedAt, nil
}

func (r *FolderRepository) UpdateWithin(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check FolderMutationCheck) (*model.Folder, error) {
	return r.updateWithin(ctx, projectID, folderID, changes, check, nil)
}

func (r *FolderRepository) MoveWithin(ctx context.Context, projectID, folderID uuid.UUID, move EntryMove, check FolderMutationCheck) (*model.Folder, error) {
	return r.updateWithin(ctx, projectID, folderID, FolderChanges{Name: &move.Name, ParentID: &move.ParentID}, check, &move)
}

func (r *FolderRepository) updateWithin(ctx context.Context, projectID, folderID uuid.UUID, changes FolderChanges, check FolderMutationCheck, move *EntryMove) (*model.Folder, error) {
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin folder update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := r.db.Queries.WithTx(tx)
	if err := q.LockProjectForFolderMutation(ctx, sqlc.LockProjectForFolderMutationParams{PgAdvisoryXactLock: AdvisoryLockFolderMutation, Column2: projectID.String()}); err != nil {
		return nil, fmt.Errorf("failed to lock project for folder update: %w", err)
	}

	row, err := q.GetFolderForMutationForUpdate(ctx, sqlc.GetFolderForMutationForUpdateParams{ID: folderID, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrEntryNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to lock folder: %w", err)
	}
	if row.Path == "/" {
		return nil, ErrModifyRoot
	}

	folder := database.FolderToModel(row)
	if check != nil {
		snapshot := FolderSnapshot{ID: folderID, ProjectID: projectID, ParentID: folder.ParentID, Path: folder.Path}
		if err := check(ctx, snapshot, newTxAccess(r.db, tx)); err != nil {
			return nil, err
		}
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

	newPath, err := r.derivePath(ctx, tx, projectID, folder)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(newPath, row.Path+"/") {
		return nil, ErrFolderMoveCycle
	}

	if move != nil {
		if move.SourcePath != row.Path || entryPath(move.ParentPath, move.Name) != newPath {
			return nil, ErrMovePathChanged
		}
		if err := move.replace(ctx, tx, projectID); err != nil {
			return nil, err
		}
	}

	result, err := q.UpdateFolderPath(ctx, sqlc.UpdateFolderPathParams{ID: folderID, Name: folder.Name, Path: newPath, ParentID: database.UUIDToNullable(folder.ParentID), DefaultTtlDays: database.IntPtrToInt32(folder.DefaultTTLDays), ProjectID: projectID})
	if err != nil {
		return nil, fmt.Errorf("failed to update folder: %w", err)
	}

	if newPath != row.Path {
		// Trashed descendants still follow their parent on restore.
		if err := q.UpdateDescendantFolderPaths(ctx, sqlc.UpdateDescendantFolderPathsParams{NewPath: newPath, OldPath: row.Path, ProjectID: projectID, OldPathEscaped: escapeLike(row.Path)}); err != nil {
			return nil, fmt.Errorf("failed to update descendant paths: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit folder update: %w", err)
	}
	return database.FolderToModel(result), nil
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
			return "", ErrInvalidEntryParent
		}
		return "", fmt.Errorf("failed to lock parent folder: %w", err)
	}

	return entryPath(parentPath, folder.Name), nil
}
