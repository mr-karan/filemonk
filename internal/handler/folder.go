package handler

import (
	"encoding/json"
	"errors"
	"net/http"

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
	if raw := r.URL.Query().Get("parent_id"); raw != "" {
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

func (h *FolderHandler) ListRoot(w http.ResponseWriter, r *http.Request) {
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
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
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
	DefaultTTLDays *int       `json:"default_ttl_days,omitempty"`
	ClearTTL       bool       `json:"clear_ttl,omitempty"`
}

type folderUpdateMode uint8

const (
	folderUpdateAll folderUpdateMode = iota
	folderUpdateName
	folderUpdateMove
	folderUpdateRetention
)

func (h *FolderHandler) Rename(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, folderUpdateName)
}

func (h *FolderHandler) Move(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, folderUpdateMove)
}

func (h *FolderHandler) UpdateRetention(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, folderUpdateRetention)
}

// Update is the compatibility endpoint for clients that send one combined
// update. Its route requires every update permission.
func (h *FolderHandler) Update(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, folderUpdateAll)
}

func (h *FolderHandler) update(w http.ResponseWriter, r *http.Request, mode folderUpdateMode) {
	project := middleware.Project(r.Context())
	folder, ok := h.projectFolder(w, r, project)
	if !ok {
		return
	}

	var req UpdateFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if !validFolderUpdateForMode(req, mode) {
		BadRequest(w, "request fields do not match this update endpoint")
		return
	}

	folder, err := h.operations.ChangeFolder(r.Context(), requestActor(r, files.ProjectAccess), project, folder, repository.FolderChanges{
		Name: req.Name, ParentID: req.ParentID, DefaultTTLDays: req.DefaultTTLDays, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, "failed to update folder")
		return
	}
	Success(w, folder)
}

func validFolderUpdateForMode(req UpdateFolderRequest, mode folderUpdateMode) bool {
	switch mode {
	case folderUpdateName:
		return req.Name != nil && req.ParentID == nil && req.DefaultTTLDays == nil && !req.ClearTTL
	case folderUpdateMove:
		return req.Name == nil && req.ParentID != nil && req.DefaultTTLDays == nil && !req.ClearTTL
	case folderUpdateRetention:
		return req.Name == nil && req.ParentID == nil && (req.DefaultTTLDays != nil || req.ClearTTL)
	case folderUpdateAll:
		return req.Name != nil || req.ParentID != nil || req.DefaultTTLDays != nil || req.ClearTTL
	default:
		return false
	}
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

func (h *FolderHandler) projectFolder(w http.ResponseWriter, r *http.Request, project *model.Project) (*model.Folder, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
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
