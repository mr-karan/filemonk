package handler

import (
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type FolderHandler struct {
	tree       *repository.TreeStore
	operations *files.Operations
}

func NewFolderHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
) *FolderHandler {
	return &FolderHandler{
		tree:       tree,
		operations: operations,
	}
}

type FolderContents struct {
	*model.Folder
	Folders     []*model.Folder `json:"folders"`
	Files       []fileReply     `json:"files"`
	AncestorIDs []uuid.UUID     `json:"ancestor_ids,omitempty"`
}

// projectContents gives every file its path.
func projectContents(folder *model.Folder, read files.FolderRead) *FolderContents {
	contents := sharedContents(folder, read)
	for i, file := range read.Files {
		contents.Files[i] = newFileReply(file, folder.Path)
	}
	return contents
}

// sharedContents leaves out file paths, like every other shared reply.
func sharedContents(folder *model.Folder, read files.FolderRead) *FolderContents {
	replies := make([]fileReply, len(read.Files))
	for i, file := range read.Files {
		replies[i] = fileReply{File: file}
	}
	return &FolderContents{Folder: folder, Folders: read.Folders, Files: replies}
}

// linkContents gives paths inside the shared folder, because a public link must
// not tell a stranger the names of the folders above it.
func linkContents(root string, folder *model.Folder, read files.FolderRead) *FolderContents {
	inLink := func(folder *model.Folder) *model.Folder {
		shown := *folder
		inside, ok := strings.CutPrefix(folder.Path+"/", strings.TrimSuffix(root, "/")+"/")
		if !ok {
			// The shared folder moved while this request ran.
			inside = folder.Name
		}
		shown.Path = path.Join("/", inside)
		return &shown
	}
	contents := sharedContents(inLink(folder), read)
	contents.Folders = make([]*model.Folder, len(read.Folders))
	for i, child := range read.Folders {
		contents.Folders[i] = inLink(child)
	}
	return contents
}

// listedPage counts the whole folder. It is nil for a folder read in one go.
func listedPage(read files.FolderRead, page *listing.Page) *Page {
	if page == nil {
		return nil
	}
	return &Page{Total: read.Total, Limit: page.Limit, Offset: page.Offset}
}

// GetTree returns the first three levels of the project tree, or the direct children of a specified folder.
func (h *FolderHandler) GetTree(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	project := middleware.Project(ctx)
	var root *model.Folder
	var err error
	depth := 3
	query := r.URL.Query()
	if query.Has("parent_id") && query.Has("parent_path") {
		conflictingParameters(w, "send parent_id or parent_path, not both")
		return
	}
	if query.Has("parent_path") {
		root, err = h.operations.FindFolder(ctx, requestActor(r, files.ProjectAccess), project, query.Get("parent_path"))
		if err != nil {
			writeJSONFileError(w, err, "failed to get parent folder")
			return
		}
		depth = 1
	} else if raw := query.Get("parent_id"); raw != "" {
		id, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			BadRequest(w, "invalid parent folder ID")
			return
		}
		root, err = h.tree.GetProjectFolder(ctx, id, project.ID)
		depth = 1
	} else {
		root, err = h.tree.GetRootFolder(ctx, project.ID, middleware.User(ctx).ID)
	}
	if err != nil {
		InternalError(w, "failed to get parent folder")
		return
	}
	if root == nil {
		NotFound(w, "folder")
		return
	}

	tree, err := h.tree.GetFolderTree(ctx, project.ID, &root.ID, depth)
	if errors.Is(err, repository.ErrFolderTreeTooLarge) {
		hint := "read one level at a time with parent_id"
		if depth == 1 {
			hint = "list this folder with limit and offset"
		}
		BadRequest(w, err.Error()+"; "+hint)
		return
	}
	if err != nil {
		InternalError(w, "failed to get folder tree")
		return
	}

	List(w, tree, nil)
}

// List returns the folder at ?path=, or the top of the project without one.
func (h *FolderHandler) List(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("path") {
		h.Get(w, r)
		return
	}
	project := middleware.Project(r.Context())

	user := middleware.User(r.Context())

	page, ok := listingPage(w, r)
	if !ok {
		return
	}

	root, err := h.tree.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to get root folder")
		return
	}

	contents, err := h.operations.ReadFolderPage(r.Context(), requestActor(r, files.ProjectAccess), project, root, page)
	if err != nil {
		writeJSONFileError(w, err, "failed to list folder contents")
		return
	}

	SuccessPage(w, projectContents(root, contents), listedPage(contents, page))
}

// CreateFolderRequest names the folder by path, or by name inside parent_id.
type CreateFolderRequest struct {
	Name           string     `json:"name"`
	ParentID       *uuid.UUID `json:"parent_id,omitempty"`
	Path           *string    `json:"path,omitempty"`
	CreateParents  bool       `json:"create_parents,omitempty"`
	DefaultTTLDays *int       `json:"default_ttl_days,omitempty"`
}

func (h *FolderHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	var req CreateFolderRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	switch {
	case req.Path != nil && (req.Name != "" || req.ParentID != nil):
		conflictingParameters(w, "send path, or name with parent_id, not both")
		return
	case req.CreateParents && req.Path == nil:
		conflictingParameters(w, "create_parents needs path")
		return
	}

	actor := requestActor(r, files.ProjectAccess)
	var folder *model.Folder
	var err error
	created := true
	if req.Path != nil {
		folder, created, err = h.operations.CreateFolderByPath(r.Context(), actor, project, *req.Path, req.CreateParents, req.DefaultTTLDays)
	} else {
		folder, err = h.operations.CreateFolder(r.Context(), actor, project, req.ParentID, req.Name, req.DefaultTTLDays)
	}
	if err != nil {
		writeJSONFileError(w, err, "failed to create folder")
		return
	}
	if !created {
		Success(w, folder)
		return
	}
	Created(w, folder)
}

func (h *FolderHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	page, ok := listingPage(w, r)
	if !ok {
		return
	}
	folder, ok := h.projectFolder(w, r, project)
	if !ok {
		return
	}

	contents, err := h.operations.ReadFolderPage(r.Context(), requestActor(r, files.ProjectAccess), project, folder, page)
	if err != nil {
		writeJSONFileError(w, err, "failed to list folder contents")
		return
	}

	// The folder page uses ancestor IDs for breadcrumbs.
	ancestorIDs, err := h.tree.GetAncestorIDs(r.Context(), project.ID, folder.Path)
	if err != nil {
		InternalError(w, "failed to list folder ancestors")
		return
	}

	result := projectContents(folder, contents)
	result.AncestorIDs = ancestorIDs

	SuccessPage(w, result, listedPage(contents, page))
}

type UpdateFolderRequest struct {
	Name           *string    `json:"name,omitempty"`
	ParentID       *uuid.UUID `json:"parent_id,omitempty"`
	ParentPath     *string    `json:"parent_path,omitempty"`
	DefaultTTLDays *int       `json:"default_ttl_days,omitempty"`
	ClearTTL       bool       `json:"clear_ttl,omitempty"`
}

// Update needs only the permissions for the fields that the request sends.
func (h *FolderHandler) Update(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	folder, ok := h.projectFolder(w, r, project)
	if !ok {
		return
	}

	var req UpdateFolderRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	switch {
	case req.ParentID != nil && req.ParentPath != nil:
		conflictingParameters(w, "send parent_id or parent_path, not both")
		return
	case req.DefaultTTLDays != nil && req.ClearTTL:
		conflictingParameters(w, "send default_ttl_days or clear_ttl, not both")
		return
	}
	actor, parentPath := requestActor(r, files.ProjectAccess), ""
	if req.ParentPath != nil {
		parent, err := h.operations.FindFolder(r.Context(), actor, project, *req.ParentPath)
		if err != nil {
			writeJSONFileError(w, err, "failed to get folder")
			return
		}
		req.ParentID, parentPath = &parent.ID, parent.Path
	}

	// A folder named by ID may move while the request runs.
	at := folder.Path
	if chi.URLParam(r, "id") != "" {
		at = ""
	}
	folder, err := h.operations.ChangeFolderAt(r.Context(), actor, project, folder, at, repository.FolderChanges{
		Name: req.Name, ParentID: req.ParentID, ParentPath: parentPath, DefaultTTLDays: req.DefaultTTLDays, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, "failed to update folder")
		return
	}
	Success(w, folder)
}

// Delete moves a subtree to the trash as one unit so restoring a folder also
// restores its contents.
func (h *FolderHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	folder, ok := h.projectFolder(w, r, project)
	if !ok {
		return
	}

	if err := h.operations.TrashFolder(r.Context(), requestActor(r, files.ProjectAccess), project, folder); err != nil {
		writeJSONFileError(w, err, "failed to delete folder")
		return
	}
	NoContent(w)
}

// projectFolder finds the folder by the ID in the URL, or by ?path= on a route
// without one.
func (h *FolderHandler) projectFolder(w http.ResponseWriter, r *http.Request, project *model.Project) (*model.Folder, bool) {
	rawID := chi.URLParam(r, "id")
	if rawID == "" {
		rawPath, ok := queryPath(w, r)
		if !ok {
			return nil, false
		}
		folder, err := h.operations.FindFolder(r.Context(), requestActor(r, files.ProjectAccess), project, rawPath)
		if err != nil {
			writeJSONFileError(w, err, "failed to get folder")
			return nil, false
		}
		return folder, true
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return nil, false
	}
	folder, err := h.tree.GetProjectFolder(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get folder")
		return nil, false
	}
	if folder == nil {
		NotFound(w, "folder")
		return nil, false
	}
	return folder, true
}
