package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/search"
)

// FileHandler handles file endpoints
type FileHandler struct {
	tree       *repository.TreeStore
	auditRepo  *repository.AuditRepository
	operations *files.Operations
}

// NewFileHandler creates a new FileHandler
func NewFileHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
	auditRepo *repository.AuditRepository,
) *FileHandler {
	return &FileHandler{
		tree:       tree,
		auditRepo:  auditRepo,
		operations: operations,
	}
}

// Get returns file metadata
func (h *FileHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.tree.GetProjectFile(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	Success(w, file)
}

// Activity returns audit activity for a file
func (h *FileHandler) Activity(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.tree.GetProjectFile(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	limit, offset := pageParams(r, 20, 200)

	filter := repository.AuditQuery{ProjectID: &project.ID,
		ResourceType: func() *string { s := "file"; return &s }(),
		ResourceID:   &file.ID,
		Limit:        limit,
		Offset:       offset,
	}

	logs, total, err := h.auditRepo.List(r.Context(), filter)
	if err != nil {
		InternalError(w, "failed to list activity")
		return
	}

	Paginated(w, logs, total, limit, offset)
}

// UpdateFileRequest represents a request to update a file
type UpdateFileRequest struct {
	Name      *string     `json:"name,omitempty"`
	FolderID  *uuid.UUID  `json:"folder_id,omitempty"`
	Metadata  model.JSONB `json:"metadata,omitempty"`
	ExpiresAt *time.Time  `json:"expires_at,omitempty"`
	ClearTTL  bool        `json:"clear_ttl,omitempty"`
}

type fileUpdateMode uint8

const (
	fileUpdateAll fileUpdateMode = iota
	fileUpdateName
	fileUpdateMove
	fileUpdateMetadata
)

func (h *FileHandler) Rename(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, fileUpdateName)
}

func (h *FileHandler) Move(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, fileUpdateMove)
}

func (h *FileHandler) UpdateMetadata(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, fileUpdateMetadata)
}

// Update is the compatibility endpoint for clients that send one combined
// update. Its route requires every update permission.
func (h *FileHandler) Update(w http.ResponseWriter, r *http.Request) {
	h.update(w, r, fileUpdateAll)
}

func (h *FileHandler) update(w http.ResponseWriter, r *http.Request, mode fileUpdateMode) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.tree.GetProjectFile(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	var req UpdateFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if !validFileUpdateForMode(req, mode) {
		BadRequest(w, "request fields do not match this update endpoint")
		return
	}

	file, err = h.operations.ChangeFile(r.Context(), requestActor(r, files.ProjectAccess), project.ID, file, repository.FileChanges{
		Name: req.Name, FolderID: req.FolderID, Metadata: req.Metadata,
		ExpiresAt: req.ExpiresAt, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, fileUpdateErrors)
		return
	}
	Success(w, file)
}

func validFileUpdateForMode(req UpdateFileRequest, mode fileUpdateMode) bool {
	switch mode {
	case fileUpdateName:
		return req.Name != nil && req.FolderID == nil && req.Metadata == nil && req.ExpiresAt == nil && !req.ClearTTL
	case fileUpdateMove:
		return req.Name == nil && req.FolderID != nil && req.Metadata == nil && req.ExpiresAt == nil && !req.ClearTTL
	case fileUpdateMetadata:
		return req.Name == nil && req.FolderID == nil && (req.Metadata != nil || req.ExpiresAt != nil || req.ClearTTL)
	case fileUpdateAll:
		return req.Name != nil || req.FolderID != nil || req.Metadata != nil || req.ExpiresAt != nil || req.ClearTTL
	default:
		return false
	}
}

// Delete moves a file to the project's trash.
//
// The route, the permission and the 204 are the same as when this destroyed
// the row; what changed is that it is now undoable. The object is deliberately
// left in storage — restoring a row whose bytes had been deleted would hand
// the user back a file that fails on download, which is worse than not
// offering restore at all. The retention sweep is what eventually deletes it.
func (h *FileHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.tree.GetProjectFile(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	if err := h.operations.TrashFile(r.Context(), requestActor(r, files.ProjectAccess), project.ID, file); err != nil {
		writeJSONFileError(w, err, fileDeleteErrors)
		return
	}
	NoContent(w)
}

// Download returns a download URL or streams the file
func (h *FileHandler) Download(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.tree.GetProjectFile(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	download, err := h.operations.Download(r.Context(), requestActor(r, files.ProjectAccess), project, file.ID, file.Content(), uuid.Nil)
	if err != nil {
		writeJSONFileError(w, err, downloadErrors)
		return
	}
	serveDownload(w, r, file, download)
}

// SearchHandler handles search endpoints
type SearchHandler struct {
	tree *repository.TreeStore
}

// NewSearchHandler creates a new SearchHandler
func NewSearchHandler(tree *repository.TreeStore) *SearchHandler {
	return &SearchHandler{
		tree: tree,
	}
}

// Search searches for files and folders
// Uploaders lists the people with live files in the project. The search
// filter panel loads it when opened, so folder views never pay for the scan.
func (h *SearchHandler) Uploaders(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}
	uploaders, err := h.tree.SearchUploaders(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to list uploaders")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	Success(w, uploaders)
}

func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	filters, err := search.Parse(r.URL.Query())
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	if !filters.Active {
		BadRequest(w, "provide a name query or search filter")
		return
	}
	result, err := h.tree.SearchProject(r.Context(), project.ID, filters.PageQuery())
	if err != nil {
		InternalError(w, "failed to search project")
		return
	}
	Success(w, result)
}
