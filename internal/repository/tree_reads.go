package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

func (r *TreeStore) GetFile(ctx context.Context, id uuid.UUID) (*model.File, error) {
	result, err := r.db.Queries.GetFileByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file: %w", err)
	}
	return fileToModel(result)
}

func (r *TreeStore) GetProjectFile(ctx context.Context, id uuid.UUID, projectID uuid.UUID) (*model.File, error) {
	result, err := r.GetProjectFileWithPath(ctx, id, projectID)
	if result == nil {
		return nil, err
	}
	return result.File, nil
}

func (r *TreeStore) GetProjectFileWithPath(ctx context.Context, id, projectID uuid.UUID) (*FileWithPath, error) {
	result, err := r.db.Queries.GetFileByIDForProject(ctx, sqlc.GetFileByIDForProjectParams{ID: id, ProjectID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file for project: %w", err)
	}
	file, err := fileToModel(result.File)
	if err != nil {
		return nil, err
	}
	return &FileWithPath{File: file, FolderPath: result.FolderPath}, nil
}

type FileWithProject struct {
	File       *model.File
	Project    *model.Project
	FolderPath string
}

func (r *TreeStore) GetFileWithProject(ctx context.Context, fileID uuid.UUID) (*FileWithProject, error) {
	result, err := r.db.Queries.GetFileWithProject(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file with project: %w", err)
	}
	file, err := fileToModel(result.File)
	if err != nil {
		return nil, err
	}
	return &FileWithProject{File: file, Project: projectToModel(result.Project), FolderPath: result.FolderPath}, nil
}

func (r *TreeStore) ListByFolder(ctx context.Context, folderID uuid.UUID) ([]*model.File, error) {
	return r.ListByFolderPage(ctx, folderID, nil, 0)
}

// ListByFolderPage reads every file after offset when limit is nil.
func (r *TreeStore) ListByFolderPage(ctx context.Context, folderID uuid.UUID, limit *int, offset int) ([]*model.File, error) {
	results, err := r.db.Queries.ListFilesByFolder(ctx, sqlc.ListFilesByFolderParams{
		FolderID: folderID,
		MaxRows:  IntPtrToInt32(limit),
		SkipRows: int32(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list files: %w", err)
	}
	return filesToModels(results)
}

type FileWithPath struct {
	*model.File
	FolderPath string
}

func (r *TreeStore) ListByFolderPath(ctx context.Context, projectID uuid.UUID, folderPath string, maxRows int32) ([]*FileWithPath, error) {
	results, err := r.db.Queries.ListFilesByFolderPath(ctx, sqlc.ListFilesByFolderPathParams{
		ProjectID: projectID,
		Path:      folderPath,
		MaxRows:   maxRows,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list files by path: %w", err)
	}

	files := make([]*FileWithPath, len(results))
	for i, row := range results {
		file, err := fileToModel(row.File)
		if err != nil {
			return nil, err
		}
		files[i] = &FileWithPath{File: file, FolderPath: row.FolderPath}
	}
	return files, nil
}

func (r *TreeStore) GetByNameInFolder(ctx context.Context, folderID uuid.UUID, name string) (*model.File, error) {
	result, err := r.db.Queries.GetFileByNameInFolder(ctx, sqlc.GetFileByNameInFolderParams{
		FolderID: folderID,
		Name:     name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file by name: %w", err)
	}
	return fileToModel(result)
}

func (r *TreeStore) GetProjectIDForFile(ctx context.Context, fileID uuid.UUID) (uuid.UUID, error) {
	projectID, err := r.db.Queries.GetProjectIDForFile(ctx, fileID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, fmt.Errorf("failed to get project ID: %w", err)
	}
	return projectID, nil
}

func (r *TreeStore) GetFolder(ctx context.Context, id uuid.UUID) (*model.Folder, error) {
	result, err := r.db.Queries.GetFolderByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get folder: %w", err)
	}
	return folderToModel(result), nil
}

func (r *TreeStore) GetProjectFolder(ctx context.Context, id, projectID uuid.UUID) (*model.Folder, error) {
	result, err := r.db.Queries.GetFolderByIDForProject(ctx, sqlc.GetFolderByIDForProjectParams{ID: id, ProjectID: projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get folder for project: %w", err)
	}
	return folderToModel(result), nil
}

func (r *TreeStore) GetRootFolder(ctx context.Context, projectID, createdBy uuid.UUID) (*model.Folder, error) {
	root, err := getRootFolder(ctx, r.db.Queries, projectID)
	if !errors.Is(err, pgx.ErrNoRows) {
		return root, err
	}

	// Projects created before atomic owner setup may lack a root.
	return mutateProject(ctx, r.db, projectID, false, func(m *projectMutation) (*model.Folder, error) {
		root, err := getRootFolder(ctx, m.q, projectID)
		if !errors.Is(err, pgx.ErrNoRows) {
			return root, err
		}
		project, err := m.q.GetProjectByID(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("find project for root folder: %w", err)
		}
		if project.PersonalOwnerID.Valid {
			return nil, ErrProjectNotFound
		}
		return createRootFolder(ctx, m.q, projectID, createdBy)
	})
}

func getRootFolder(ctx context.Context, q *sqlc.Queries, projectID uuid.UUID) (*model.Folder, error) {
	row, err := q.GetRootFolder(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to get root folder: %w", err)
	}
	return folderToModel(row), nil
}

func createRootFolder(ctx context.Context, q *sqlc.Queries, projectID, createdBy uuid.UUID) (*model.Folder, error) {
	row, err := q.CreateFolder(ctx, sqlc.CreateFolderParams{
		ID:        NewUUID(),
		ProjectID: projectID,
		Path:      rootPath,
		CreatedBy: createdBy,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create project root folder: %w", err)
	}
	return folderToModel(row), nil
}

func (r *TreeStore) ListByParent(ctx context.Context, projectID uuid.UUID, parentID *uuid.UUID) ([]*model.Folder, error) {
	if parentID == nil {
		results, err := r.db.Queries.ListRootFolders(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("failed to list folders: %w", err)
		}
		return foldersToModels(results), nil
	}
	return r.ListByParentPage(ctx, projectID, *parentID, nil, 0)
}

// ListByParentPage reads every folder after offset when limit is nil.
func (r *TreeStore) ListByParentPage(ctx context.Context, projectID, parentID uuid.UUID, limit *int, offset int) ([]*model.Folder, error) {
	results, err := r.db.Queries.ListFoldersByParent(ctx, sqlc.ListFoldersByParentParams{
		ProjectID: projectID,
		ParentID:  UUIDToNullable(&parentID),
		MaxRows:   IntPtrToInt32(limit),
		SkipRows:  int32(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list folders: %w", err)
	}
	return foldersToModels(results), nil
}

// CountEntries counts what ListByParent and ListByFolder would return.
func (r *TreeStore) CountEntries(ctx context.Context, projectID, folderID uuid.UUID) (folders, files int, err error) {
	row, err := r.db.Queries.CountFolderEntries(ctx, sqlc.CountFolderEntriesParams{ProjectID: projectID, FolderID: folderID})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count folder entries: %w", err)
	}
	return int(row.Folders), int(row.Files), nil
}

func (r *TreeStore) ListFoldersByPath(ctx context.Context, projectID uuid.UUID, rootPath string, maxRows int32) ([]*model.Folder, error) {
	rows, err := r.db.Queries.ListFoldersByPath(ctx, sqlc.ListFoldersByPathParams{
		ProjectID: projectID,
		RootPath:  rootPath,
		MaxRows:   maxRows,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list folders by path: %w", err)
	}
	return foldersToModels(rows), nil
}

func (r *TreeStore) GetFolderByPath(ctx context.Context, projectID uuid.UUID, folderPath string) (*model.Folder, error) {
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
	return folderToModel(result), nil
}

func (r *TreeStore) GetInheritedTTL(ctx context.Context, folderID uuid.UUID) (*int, error) {
	result, err := r.db.Queries.GetInheritedTTL(ctx, folderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get inherited TTL: %w", err)
	}
	return Int32PtrToInt(result), nil
}

const maxTreeFolders = 10_000

var ErrFolderTreeTooLarge = errors.New("the folder tree has more than 10,000 folders")

type FolderTreeNode struct {
	*model.Folder
	Children []*FolderTreeNode `json:"children,omitempty"`
}

func (r *TreeStore) GetFolderTree(ctx context.Context, projectID uuid.UUID, rootID *uuid.UUID, maxDepth int) ([]*FolderTreeNode, error) {
	if maxDepth <= 0 {
		return nil, nil
	}

	results, err := r.db.Queries.GetFolderTree(ctx, sqlc.GetFolderTreeParams{RootID: UUIDToNullable(rootID), ProjectID: projectID, MaxDepth: int32(maxDepth), MaxRows: maxTreeFolders + 1})
	if err != nil {
		return nil, fmt.Errorf("failed to get folder tree: %w", err)
	}
	if len(results) > maxTreeFolders {
		return nil, ErrFolderTreeTooLarge
	}

	foldersByID := make(map[uuid.UUID]*FolderTreeNode)
	var allFolders []*FolderTreeNode

	for _, row := range results {
		f := folderToModel(row)
		node := &FolderTreeNode{Folder: f}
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

// GetAncestorIDs orders the IDs from the root through the folder's parent.
func (r *TreeStore) GetAncestorIDs(ctx context.Context, projectID uuid.UUID, folderPath string) ([]uuid.UUID, error) {
	paths := ancestorPaths(folderPath)
	if len(paths) == 0 {
		return nil, nil
	}
	results, err := r.db.Queries.GetAncestorFolders(ctx, sqlc.GetAncestorFoldersParams{ProjectID: projectID, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("failed to get ancestor IDs: %w", err)
	}

	pathToID := make(map[string]uuid.UUID)
	for _, row := range results {
		pathToID[row.Path] = row.ID
	}

	result := make([]uuid.UUID, 0, len(paths))
	for _, p := range paths {
		if id, ok := pathToID[p]; ok {
			result = append(result, id)
		}
	}

	return result, nil
}

// GetAncestorDetails orders live folders from the root through the folder's parent.
func (r *TreeStore) GetAncestorDetails(ctx context.Context, projectID uuid.UUID, folderPath string) ([]*model.Folder, error) {
	paths := ancestorPaths(folderPath)
	if len(paths) == 0 {
		return nil, nil
	}
	rows, err := r.db.Queries.GetAncestorFolderDetails(ctx, sqlc.GetAncestorFolderDetailsParams{ProjectID: projectID, Paths: paths})
	if err != nil {
		return nil, fmt.Errorf("failed to get ancestor folders: %w", err)
	}
	return foldersToModels(rows), nil
}

// ReadSnapshot keeps inherited authorization and subtree reads on the same
// tree even if a concurrent move or rename reuses a folder's path.
func (r *TreeStore) ReadSnapshot(ctx context.Context, read func(*DB) error) error {
	return pgx.BeginTxFunc(ctx, r.db.Pool, pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	}, func(tx pgx.Tx) error {
		return read(&DB{Queries: r.db.Queries.WithTx(tx)})
	})
}
