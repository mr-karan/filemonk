package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// FolderHandler handles folder endpoints
type FolderHandler struct {
	folderRepo   *repository.FolderRepository
	fileRepo     *repository.FileRepository
	trashRepo    *repository.TrashRepository
	auditService *service.AuditService
}

// NewFolderHandler creates a new FolderHandler
func NewFolderHandler(
	folderRepo *repository.FolderRepository,
	fileRepo *repository.FileRepository,
	trashRepo *repository.TrashRepository,
	auditService *service.AuditService,
) *FolderHandler {
	return &FolderHandler{
		folderRepo:   folderRepo,
		fileRepo:     fileRepo,
		trashRepo:    trashRepo,
		auditService: auditService,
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

	root, err := h.folderRepo.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to get root folder")
		return
	}

	tree, err := h.folderRepo.GetFolderTree(r.Context(), project.ID, &root.ID, 3)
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
	root, err := h.folderRepo.GetRootFolder(r.Context(), project.ID, user.ID)
	if err != nil {
		InternalError(w, "failed to get root folder")
		return
	}

	// Get subfolders (child folders of root)
	folders, err := h.folderRepo.ListByParent(r.Context(), project.ID, &root.ID)
	if err != nil {
		InternalError(w, "failed to list folders")
		return
	}

	// Get files in root
	files, err := h.fileRepo.ListByFolder(r.Context(), root.ID)
	if err != nil {
		InternalError(w, "failed to list files")
		return
	}

	result := &FolderContents{
		Folder:  root,
		Folders: folders,
		Files:   files,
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

	user := middleware.GetUserFromContext(r.Context())

	var req CreateFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	// Validate name
	if !isValidFolderName(req.Name) {
		BadRequest(w, "invalid folder name")
		return
	}

	// Validate default_ttl_days if provided
	if req.DefaultTTLDays != nil && *req.DefaultTTLDays <= 0 {
		BadRequest(w, "default_ttl_days must be greater than 0")
		return
	}

	// If no parent specified, use root folder
	var parentID *uuid.UUID
	if req.ParentID != nil {
		// Verify parent exists and belongs to project
		parent, err := h.folderRepo.GetByID(r.Context(), *req.ParentID)
		if err != nil {
			InternalError(w, "failed to get parent folder")
			return
		}
		if parent == nil || parent.ProjectID != project.ID {
			BadRequest(w, "invalid parent folder")
			return
		}
		parentID = req.ParentID
	} else {
		root, err := h.folderRepo.GetRootFolder(r.Context(), project.ID, user.ID)
		if err != nil {
			InternalError(w, "failed to get root folder")
			return
		}
		parentID = &root.ID
	}

	folder := &model.Folder{
		ProjectID:      project.ID,
		ParentID:       parentID,
		Name:           req.Name,
		DefaultTTLDays: req.DefaultTTLDays,
		CreatedBy:      user.ID,
	}

	if err := h.folderRepo.Create(r.Context(), folder); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "folder with this name already exists")
			return
		}
		InternalError(w, "failed to create folder")
		return
	}

	// Log audit event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "folder.create",
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": folder.Name, "path": folder.Path},
	})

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

	folder, err := h.folderRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return
	}
	if folder == nil || folder.ProjectID != project.ID {
		NotFound(w, "folder not found")
		return
	}

	// Get subfolders
	folders, err := h.folderRepo.ListByParent(r.Context(), project.ID, &id)
	if err != nil {
		InternalError(w, "failed to list folders")
		return
	}

	// Get files
	files, err := h.fileRepo.ListByFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to list files")
		return
	}

	// Get ancestor IDs for breadcrumb navigation
	ancestorIDs, err := h.folderRepo.GetAncestorIDs(r.Context(), project.ID, folder.Path)
	if err != nil {
		// Non-fatal, continue without ancestors
		ancestorIDs = nil
	}

	result := &FolderContents{
		Folder:      folder,
		Folders:     folders,
		Files:       files,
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

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return
	}

	folder, err := h.folderRepo.GetByID(r.Context(), id)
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

	oldPath := folder.Path
	oldName := folder.Name

	if req.Name != nil {
		if !isValidFolderName(*req.Name) {
			BadRequest(w, "invalid folder name")
			return
		}
		folder.Name = *req.Name
	}

	if req.ParentID != nil {
		// Verify new parent exists
		parent, err := h.folderRepo.GetByID(r.Context(), *req.ParentID)
		if err != nil {
			InternalError(w, "failed to get parent folder")
			return
		}
		if parent == nil || parent.ProjectID != project.ID {
			BadRequest(w, "invalid parent folder")
			return
		}
		// Prevent moving folder into itself
		if *req.ParentID == folder.ID {
			BadRequest(w, "cannot move folder into itself")
			return
		}
		// Prevent moving folder into its descendants (would create cycle)
		if strings.HasPrefix(parent.Path, folder.Path+"/") {
			BadRequest(w, "cannot move folder into its descendant")
			return
		}
		folder.ParentID = req.ParentID
	}

	if req.ClearTTL {
		folder.DefaultTTLDays = nil
	} else if req.DefaultTTLDays != nil {
		if *req.DefaultTTLDays <= 0 {
			BadRequest(w, "default_ttl_days must be greater than 0")
			return
		}
		folder.DefaultTTLDays = req.DefaultTTLDays
	}

	// One transaction: renaming the folder and rewriting its descendants'
	// paths must both land, or neither.
	if err := h.folderRepo.Relocate(r.Context(), project.ID, folder); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "folder with this name already exists")
			return
		}
		InternalError(w, "failed to update folder")
		return
	}

	// Log audit event
	action := "folder.rename"
	if req.ParentID != nil {
		action = "folder.move"
	}
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       action,
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"old_name": oldName, "new_name": folder.Name, "old_path": oldPath, "new_path": folder.Path},
	})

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

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return
	}

	folder, err := h.folderRepo.GetByID(r.Context(), id)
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

	if err := h.trashRepo.TrashFolder(r.Context(), project.ID, id, user.ID); err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "folder not found")
			return
		}
		// Refusing the project root is a decision about the request, not a
		// fault: reporting it as a server error told the caller nothing and
		// implied something had gone wrong.
		if errors.Is(err, repository.ErrCannotTrashRoot) {
			Forbidden(w, "the project root cannot be deleted")
			return
		}
		InternalError(w, "failed to delete folder")
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "folder.delete",
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": folder.Name, "path": folder.Path},
	})

	NoContent(w)
}

// isValidFolderName checks if a folder name is valid
func isValidFolderName(name string) bool {
	if len(name) == 0 || len(name) > 255 {
		return false
	}
	// Disallow path separators and special characters
	for _, c := range name {
		if c == '/' || c == '\\' || c == '\x00' {
			return false
		}
	}
	// Disallow names that are only dots
	if name == "." || name == ".." {
		return false
	}
	return true
}

// isDuplicateError checks if an error is a duplicate key error
func isDuplicateError(err error) bool {
	if err == nil {
		return false
	}
	return contains(err.Error(), "duplicate") || contains(err.Error(), "unique")
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
