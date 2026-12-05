package service

import (
	"context"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type ResourceKind int

const (
	ResourceRoot ResourceKind = iota
	ResourceFolder
	ResourceFile
	ResourceNotFound
)

type ResolveResult struct {
	Kind   ResourceKind
	Folder *model.Folder // set for ResourceRoot and ResourceFolder
	File   *model.File   // set for ResourceFile
	Parent *model.Folder // parent folder of File (set for ResourceFile)
}

type PathResolver struct {
	tree *repository.TreeStore
}

func NewPathResolver(tree *repository.TreeStore) *PathResolver {
	return &PathResolver{tree: tree}
}

func normalizePath(p string) string {
	clean := path.Clean("/" + p)
	if clean == "" || clean == "." {
		return "/"
	}
	return clean
}

// Resolve maps a WebDAV path (relative to the project root) to a resource.
func (r *PathResolver) Resolve(ctx context.Context, project *model.Project, rawPath string, createdBy uuid.UUID) (*ResolveResult, error) {
	p := normalizePath(rawPath)

	if p == "/" {
		root, err := r.tree.GetRootFolder(ctx, project.ID, createdBy)
		if err != nil {
			return nil, err
		}
		return &ResolveResult{Kind: ResourceRoot, Folder: root}, nil
	}

	folder, err := r.tree.GetFolderByPath(ctx, project.ID, p)
	if err != nil {
		return nil, err
	}
	if folder != nil {
		return &ResolveResult{Kind: ResourceFolder, Folder: folder}, nil
	}

	parentPath := path.Dir(p)
	name := path.Base(p)

	var parentFolder *model.Folder
	if parentPath == "/" || parentPath == "." || parentPath == "" {
		parentFolder, err = r.tree.GetRootFolder(ctx, project.ID, createdBy)
	} else {
		parentFolder, err = r.tree.GetFolderByPath(ctx, project.ID, parentPath)
	}
	if err != nil {
		return nil, err
	}
	if parentFolder == nil {
		return &ResolveResult{Kind: ResourceNotFound}, nil
	}

	file, err := r.tree.GetByNameInFolder(ctx, parentFolder.ID, name)
	if err != nil {
		return nil, err
	}
	if file != nil {
		return &ResolveResult{Kind: ResourceFile, File: file, Parent: parentFolder}, nil
	}

	return &ResolveResult{Kind: ResourceNotFound}, nil
}

// ResolveParent resolves the parent collection for a given path.
// Returns the parent folder and the resource's base name.
// Returns (nil, "", nil) if the parent path does not exist.
func (r *PathResolver) ResolveParent(ctx context.Context, project *model.Project, rawPath string, createdBy uuid.UUID) (*model.Folder, string, error) {
	p := normalizePath(rawPath)
	name := path.Base(p)
	parentPath := path.Dir(p)

	var (
		folder *model.Folder
		err    error
	)

	if parentPath == "/" || parentPath == "." || parentPath == "" || strings.TrimLeft(parentPath, "/") == "" {
		folder, err = r.tree.GetRootFolder(ctx, project.ID, createdBy)
	} else {
		folder, err = r.tree.GetFolderByPath(ctx, project.ID, parentPath)
	}
	if err != nil {
		return nil, "", err
	}
	return folder, name, nil
}
