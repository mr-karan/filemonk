package files

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// maxNewFolders bounds the parents one request can create.
const maxNewFolders = 20

var (
	ErrInvalidPath       = errors.New("invalid path: separate the folder names with a slash, such as Reports/2026")
	ErrFolderNotFound    = errors.New("folder not found")
	ErrFileNotFound      = errors.New("file not found")
	ErrNotAFolder        = errors.New("not a folder")
	ErrNotAFile          = errors.New("not a file")
	ErrTooManyNewFolders = fmt.Errorf("one request can create at most %d parent folders", maxNewFolders)
	ErrFolderMoved       = fmt.Errorf("the folder moved while the request ran; send it again: %w", repository.ErrRevisionConflict)
)

// PathError names the path that a missing entry, or one of the wrong kind, is about.
type PathError struct {
	Path string
	// CanCreate means the same request with create_parents would succeed.
	CanCreate bool
	cause     error
}

func (e *PathError) Error() string { return e.cause.Error() + ": " + e.Path }
func (e *PathError) Unwrap() error { return e.cause }

// parseFolderPath returns the path the way folders store it. The slash at
// either end is optional, and "/" is the project root.
func parseFolderPath(raw string) (string, error) {
	if raw == "/" {
		return raw, nil
	}
	folderPath := strings.TrimSuffix(strings.TrimPrefix(raw, "/"), "/")
	for name := range strings.SplitSeq(folderPath, "/") {
		if !ValidName(name) {
			return "", ErrInvalidPath
		}
	}
	return "/" + folderPath, nil
}

func (o *Operations) lookupFolder(ctx context.Context, actor Actor, project *model.Project, folderPath string) (*model.Folder, error) {
	if folderPath == "/" {
		return o.deps.Tree.GetRootFolder(ctx, project.ID, actor.Principal.ID)
	}
	return o.deps.Tree.GetFolderByPath(ctx, project.ID, folderPath)
}

// FindFolder returns the folder at a path from the project root.
func (o *Operations) FindFolder(ctx context.Context, actor Actor, project *model.Project, rawPath string) (*model.Folder, error) {
	if _, err := o.require(ctx, actor, authorization.ProjectResource(project.ID), authorization.ActionFolderRead); err != nil {
		return nil, err
	}
	folder, _, err := o.Destination(ctx, actor, project, rawPath, false)
	if pathErr, ok := errors.AsType[*PathError](err); ok {
		pathErr.CanCreate = false
	}
	return folder, err
}

// FindFile returns the file at a path from the project root.
func (o *Operations) FindFile(ctx context.Context, actor Actor, project *model.Project, rawPath string) (*repository.FileWithPath, error) {
	if _, err := o.require(ctx, actor, authorization.ProjectResource(project.ID), authorization.ActionFileRead); err != nil {
		return nil, err
	}
	file, folder, err := o.findEntry(ctx, actor, project, rawPath)
	if folder != nil {
		return nil, &PathError{Path: folder.Path, cause: ErrNotAFile}
	}
	if pathErr, ok := errors.AsType[*PathError](err); ok && errors.Is(err, repository.ErrEntryNotFound) {
		pathErr.cause = ErrFileNotFound
	}
	return file, err
}

// FindEntry returns the file or the folder at a path from the project root. A
// slash at the end means a folder.
func (o *Operations) FindEntry(ctx context.Context, actor Actor, project *model.Project, rawPath string) (*repository.FileWithPath, *model.Folder, error) {
	if _, err := o.require(ctx, actor, authorization.ProjectResource(project.ID), authorization.ActionFileRead, authorization.ActionFolderRead); err != nil {
		return nil, nil, err
	}
	return o.findEntry(ctx, actor, project, rawPath)
}

func (o *Operations) findEntry(ctx context.Context, actor Actor, project *model.Project, rawPath string) (*repository.FileWithPath, *model.Folder, error) {
	entryPath, err := parseFolderPath(rawPath)
	if err != nil {
		return nil, nil, err
	}
	folder, err := o.lookupFolder(ctx, actor, project, entryPath)
	if folder != nil || err != nil {
		return nil, folder, err
	}
	parent, err := o.lookupFolder(ctx, actor, project, path.Dir(entryPath))
	if err != nil {
		return nil, nil, err
	}
	if parent != nil {
		file, err := o.deps.Tree.GetByNameInFolder(ctx, parent.ID, path.Base(entryPath))
		if err != nil {
			return nil, nil, err
		}
		if file != nil && strings.HasSuffix(rawPath, "/") {
			return nil, nil, &PathError{Path: entryPath, cause: ErrNotAFolder}
		}
		if file != nil {
			return &repository.FileWithPath{File: file, FolderPath: parent.Path}, nil, nil
		}
	}
	return nil, nil, &PathError{Path: entryPath, cause: repository.ErrEntryNotFound}
}

// Destination finds the folder at a path from the project root. With create,
// the path may end in folders that do not exist yet: it then returns the
// deepest folder that does, and the names to create below it.
func (o *Operations) Destination(ctx context.Context, actor Actor, project *model.Project, rawPath string, create bool) (folder *model.Folder, missing []string, err error) {
	folderPath, err := parseFolderPath(rawPath)
	if err != nil {
		return nil, nil, err
	}
	notFound := &PathError{Path: folderPath, CanCreate: true, cause: ErrFolderNotFound}
	for at := folderPath; ; at = path.Dir(at) {
		if folder, err = o.lookupFolder(ctx, actor, project, at); err != nil {
			return nil, nil, err
		}
		if folder != nil {
			break
		}
		if len(missing) == maxNewFolders {
			if !create {
				return nil, nil, notFound
			}
			return nil, nil, ErrTooManyNewFolders
		}
		missing = slices.Insert(missing, 0, path.Base(at))
	}
	if len(missing) == 0 {
		return folder, nil, nil
	}
	file, err := o.deps.Tree.GetByNameInFolder(ctx, folder.ID, missing[0])
	if err != nil {
		return nil, nil, err
	}
	if file != nil {
		return nil, nil, &PathError{Path: path.Join(folder.Path, file.Name), cause: ErrNotAFolder}
	}
	if !create {
		return nil, nil, notFound
	}
	return folder, missing, nil
}

func (o *Operations) makeFolders(ctx context.Context, actor Actor, project *model.Project, parentID uuid.UUID, parentPath string, names []string) (*model.Folder, error) {
	folder := &model.Folder{ID: parentID, Path: parentPath}
	for _, name := range names {
		var err error
		if folder, _, err = o.createOrFindFolder(ctx, actor, project, folder, name); err != nil {
			return nil, err
		}
	}
	return folder, nil
}

// createOrFindFolder also succeeds when another request made the folder first.
func (o *Operations) createOrFindFolder(ctx context.Context, actor Actor, project *model.Project, parent *model.Folder, name string) (folder *model.Folder, created bool, err error) {
	folder, err = o.CreateFolderAt(ctx, actor, project, &parent.ID, parent.Path, name, nil)
	if !repository.IsUniqueViolation(err) {
		return folder, err == nil, err
	}
	at := path.Join(parent.Path, name)
	folder, err = o.deps.Tree.GetFolderByPath(ctx, project.ID, at)
	if err == nil && folder == nil {
		err = &PathError{Path: at, cause: ErrNotAFolder}
	}
	return folder, false, err
}

// CreateFolderByPath creates the last folder of the path. With parents, it also
// makes the folders above it, and a folder that already exists is not an error
// unless the caller asked for a lifetime it may not have.
func (o *Operations) CreateFolderByPath(ctx context.Context, actor Actor, project *model.Project, rawPath string, parents bool, ttl *int) (folder *model.Folder, created bool, err error) {
	folderPath, err := parseFolderPath(rawPath)
	if err != nil {
		return nil, false, err
	}
	if folderPath == "/" {
		return nil, false, ErrInvalidPath
	}
	if err := o.validateFolderTTL(project, ttl); err != nil {
		return nil, false, err
	}
	parent, missing, err := o.Destination(ctx, actor, project, path.Dir(folderPath), parents)
	if err != nil {
		return nil, false, err
	}
	if len(missing) > 0 {
		if parent, err = o.makeFolders(ctx, actor, project, parent.ID, parent.Path, missing); err != nil {
			return nil, false, err
		}
	}
	name := path.Base(folderPath)
	if parents && ttl == nil {
		return o.createOrFindFolder(ctx, actor, project, parent, name)
	}
	folder, err = o.CreateFolderAt(ctx, actor, project, &parent.ID, parent.Path, name, ttl)
	return folder, err == nil, err
}
