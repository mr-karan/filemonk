package service

import (
	"context"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// ResourceKind classifies what a resolved WebDAV path points to.
type ResourceKind int

const (
	// ResourceRoot is the project root collection ("/").
	ResourceRoot ResourceKind = iota
	// ResourceFolder is a non-root folder.
	ResourceFolder
	// ResourceFile is a file.
	ResourceFile
	// ResourceNotFound means nothing matched the path.
	ResourceNotFound
)

// ResolveResult is returned by PathResolver.Resolve.
type ResolveResult struct {
	Kind   ResourceKind
	Folder *model.Folder // set for ResourceRoot and ResourceFolder
	File   *model.File   // set for ResourceFile
	Parent *model.Folder // parent folder of File (set for ResourceFile)
}

// PathResolver resolves WebDAV URL paths to model objects within a project.
type PathResolver struct {
	folderRepo *repository.FolderRepository
	fileRepo   *repository.FileRepository
}

// NewPathResolver creates a new PathResolver.
func NewPathResolver(folderRepo *repository.FolderRepository, fileRepo *repository.FileRepository) *PathResolver {
	return &PathResolver{folderRepo: folderRepo, fileRepo: fileRepo}
}

// normalizePath cleans a WebDAV request path and ensures it starts with "/".
// An empty or "." result is treated as "/".
func normalizePath(p string) string {
	clean := path.Clean("/" + p)
	if clean == "" || clean == "." {
		return "/"
	}
	return clean
}

// Resolve maps a WebDAV path (relative to the project root) to a resource.
//
// Algorithm:
//  1. Normalize the path.
//  2. If the result is "/" → return the root folder (creating it if absent).
//  3. Try to find a folder with that exact path.
//  4. Otherwise split into dir + basename; resolve the parent folder and
//     look for a file named basename inside it.
func (r *PathResolver) Resolve(ctx context.Context, project *model.Project, rawPath string, createdBy uuid.UUID) (*ResolveResult, error) {
	p := normalizePath(rawPath)

	// Root
	if p == "/" {
		root, err := r.folderRepo.GetRootFolder(ctx, project.ID, createdBy)
		if err != nil {
			return nil, err
		}
		return &ResolveResult{Kind: ResourceRoot, Folder: root}, nil
	}

	// Try as a folder first.
	folder, err := r.folderRepo.GetByPath(ctx, project.ID, p)
	if err != nil {
		return nil, err
	}
	if folder != nil {
		return &ResolveResult{Kind: ResourceFolder, Folder: folder}, nil
	}

	// Try as a file: parent = dir(p), name = base(p).
	parentPath := path.Dir(p)
	name := path.Base(p)

	var parentFolder *model.Folder
	if parentPath == "/" || parentPath == "." || parentPath == "" {
		parentFolder, err = r.folderRepo.GetRootFolder(ctx, project.ID, createdBy)
	} else {
		parentFolder, err = r.folderRepo.GetByPath(ctx, project.ID, parentPath)
	}
	if err != nil {
		return nil, err
	}
	if parentFolder == nil {
		return &ResolveResult{Kind: ResourceNotFound}, nil
	}

	file, err := r.fileRepo.GetByNameInFolder(ctx, parentFolder.ID, name)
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
		folder, err = r.folderRepo.GetRootFolder(ctx, project.ID, createdBy)
	} else {
		folder, err = r.folderRepo.GetByPath(ctx, project.ID, parentPath)
	}
	if err != nil {
		return nil, "", err
	}
	return folder, name, nil
}
