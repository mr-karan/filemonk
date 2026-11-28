package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// FolderHandler handles folder endpoints
type FolderHandler struct {
	tree       *repository.TreeStore
	operations *files.Operations
}

// NewFolderHandler creates a new FolderHandler
func NewFolderHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
) *FolderHandler {
	return &FolderHandler{
		tree:       tree,
		operations: operations,
	}
}

// FolderContents represents a folder with its contents
type FolderContents struct {
	*model.Folder
	Folders     []*model.Folder `json:"folders"`
	Files       []*model.File   `json:"files"`
	AncestorIDs []uuid.UUID     `json:"ancestor_ids,omitempty"`
}

// GetTree returns folder tree up to 3 levels deep
func (h *FolderHandler) GetTree(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	root, err := h.tree.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to get root folder")
		return
	}

	tree, err := h.tree.GetFolderTree(r.Context(), project.ID, &root.ID, 3)
	if err != nil {
		InternalError(w, "failed to get folder tree")
		return
	}

	Success(w, tree)
}

// ListRoot lists root folders for a project
func (h *FolderHandler) ListRoot(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	// Get or create root folder
	root, err := h.tree.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to get root folder")
		return
	}

	contents, err := listing.Read(r.Context(), h.tree, root)
	if err != nil {
		InternalError(w, "failed to list folder contents")
		return
	}

	result := &FolderContents{
		Folder:  root,
		Folders: contents.Folders,
		Files:   contents.Files,
	}

	Success(w, result)
}

// CreateFolderRequest represents a request to create a folder
type CreateFolderRequest struct {
	Name           string     `json:"name"`
	ParentID       *uuid.UUID `json:"parent_id,omitempty"`
	DefaultTTLDays *int       `json:"default_ttl_days,omitempty"`
}

// Create creates a new folder
func (h *FolderHandler) Create(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	var req CreateFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	folder, err := h.operations.CreateFolder(r.Context(), requestActor(r, files.ProjectAccess), project.ID, req.ParentID, req.Name, req.DefaultTTLDays)
	if err != nil {
		writeJSONFileError(w, err, folderCreateErrors)
		return
	}
	Created(w, folder)
}

// Get returns a folder with its contents
func (h *FolderHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return
	}

	folder, err := h.tree.GetFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return
	}
	if folder == nil || folder.ProjectID != project.ID {
		NotFound(w, "folder not found")
		return
	}

	contents, err := listing.Read(r.Context(), h.tree, folder)
	if err != nil {
		InternalError(w, "failed to list folder contents")
		return
	}

	// Get ancestor IDs for breadcrumb navigation
	ancestorIDs, err := h.tree.GetAncestorIDs(r.Context(), project.ID, folder.Path)
	if err != nil {
		// Non-fatal, continue without ancestors
		ancestorIDs = nil
	}

	result := &FolderContents{
		Folder:      folder,
		Folders:     contents.Folders,
		Files:       contents.Files,
		AncestorIDs: ancestorIDs,
	}

	Success(w, result)
}

// UpdateFolderRequest represents a request to update a folder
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
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return
	}

	folder, err := h.tree.GetFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return
	}
	if folder == nil || folder.ProjectID != project.ID {
		NotFound(w, "folder not found")
		return
	}

	// Cannot rename/move root folder
	if folder.Path == "/" {
		BadRequest(w, "cannot modify root folder")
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

	folder, err = h.operations.ChangeFolder(r.Context(), requestActor(r, files.ProjectAccess), folder, repository.FolderChanges{
		Name: req.Name, ParentID: req.ParentID, DefaultTTLDays: req.DefaultTTLDays, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, folderUpdateErrors)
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

// Delete moves a folder and everything under it to the project's trash.
//
// The whole subtree goes in one stamp, so it comes back out as one act too —
// a restore that returned a folder without its contents would be a different
// kind of data loss. No object is touched; see FileHandler.Delete.
func (h *FolderHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return
	}

	folder, err := h.tree.GetFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return
	}
	if folder == nil || folder.ProjectID != project.ID {
		NotFound(w, "folder not found")
		return
	}

	// Cannot delete root folder
	if folder.Path == "/" {
		BadRequest(w, "cannot delete root folder")
		return
	}

	if err := h.operations.TrashFolder(r.Context(), requestActor(r, files.ProjectAccess), folder); err != nil {
		writeJSONFileError(w, err, folderDeleteErrors)
		return
	}
	NoContent(w)
}
