package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

// FileHandler handles file endpoints
type FileHandler struct {
	fileRepo       *repository.FileRepository
	folderRepo     *repository.FolderRepository
	projectRepo    *repository.ProjectRepository
	auditRepo      *repository.AuditRepository
	trashRepo      *repository.TrashRepository
	storageManager *storage.Manager
	auditService   *service.AuditService
	settings       *service.SettingsService
}

// NewFileHandler creates a new FileHandler
func NewFileHandler(
	fileRepo *repository.FileRepository,
	folderRepo *repository.FolderRepository,
	projectRepo *repository.ProjectRepository,
	auditRepo *repository.AuditRepository,
	trashRepo *repository.TrashRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	settings *service.SettingsService,
) *FileHandler {
	return &FileHandler{
		fileRepo:       fileRepo,
		folderRepo:     folderRepo,
		projectRepo:    projectRepo,
		auditRepo:      auditRepo,
		trashRepo:      trashRepo,
		storageManager: storageManager,
		auditService:   auditService,
		settings:       settings,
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

	file, err := h.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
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

	file, err := h.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 200 {
		limit = 20
	}

	filter := repository.AuditFilter{
		ResourceType: func() *string { s := "file"; return &s }(),
		ResourceID:   &file.ID,
		Limit:        limit,
		Offset:       offset,
	}

	logs, total, err := h.auditRepo.List(r.Context(), project.ID, filter)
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

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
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

	oldName := file.Name

	if req.Name != nil {
		if !isValidFileName(*req.Name) {
			BadRequest(w, "invalid file name")
			return
		}
		if *req.Name != file.Name {
			policy := h.settings.UploadPolicy()
			if !policy.Allows(*req.Name) {
				FileTypeNotAllowed(w, *req.Name, policy)
				return
			}
		}
		file.Name = *req.Name
	}

	if req.FolderID != nil {
		// Verify destination folder exists and belongs to project
		destFolder, err := h.folderRepo.GetByID(r.Context(), *req.FolderID)
		if err != nil {
			InternalError(w, "failed to get destination folder")
			return
		}
		if destFolder == nil || destFolder.ProjectID != project.ID {
			BadRequest(w, "invalid destination folder")
			return
		}
		file.FolderID = *req.FolderID
	}

	if req.Metadata != nil {
		file.Metadata = req.Metadata
	}

	if req.ClearTTL {
		file.ExpiresAt = nil
	} else if req.ExpiresAt != nil {
		file.ExpiresAt = req.ExpiresAt
	}

	if err := h.fileRepo.Update(r.Context(), file); err != nil {
		if isDuplicateError(err) {
			Conflict(w, "file with this name already exists in the destination folder")
			return
		}
		InternalError(w, "failed to update file")
		return
	}

	// Log audit event
	action := "file.metadata"
	if req.Name != nil {
		action = "file.rename"
	}
	if req.FolderID != nil {
		action = "file.move"
	}
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       action,
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"old_name": oldName, "new_name": file.Name},
	})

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

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	if err := h.trashRepo.TrashFile(r.Context(), project.ID, id, user.ID); err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "file not found")
			return
		}
		InternalError(w, "failed to delete file")
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.delete",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes},
	})

	NoContent(w)
}

// Download returns a download URL or streams the file
func (h *FileHandler) Download(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	backend := h.storageManager.GetBackendForProject(project)
	if serveArchive(w, r, file, backend, func(entry string) bool {
		h.auditService.Log(r.Context(), &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "file.download",
			ResourceType: "file",
			ResourceID:   file.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"name": file.Name, "entry_path": entry},
		})
		return true
	}) {
		return
	}

	// Log download event
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.download",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name},
	})

	// Redirect only when the backend can expire the URL. The handler must stream
	// local files because their URL may be permanent.
	url := ""
	if r.URL.Query().Get("preview") != "1" && storage.CanExpirePresignedURLs(backend) {
		url, err = backend.GetPresignedURL(r.Context(), file.StorageKey, file.Name, sharePresignTTL)
		if err != nil {
			url = ""
		}
	}
	if url != "" {
		http.Redirect(w, r, url, http.StatusTemporaryRedirect)
		return
	}

	reader, err := backend.Get(r.Context(), file.StorageKey)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	serveFileDownload(w, r, file, reader)
}

// SearchHandler handles search endpoints
type SearchHandler struct {
	fileRepo   *repository.FileRepository
	folderRepo *repository.FolderRepository
}

// NewSearchHandler creates a new SearchHandler
func NewSearchHandler(fileRepo *repository.FileRepository, folderRepo *repository.FolderRepository) *SearchHandler {
	return &SearchHandler{
		fileRepo:   fileRepo,
		folderRepo: folderRepo,
	}
}

// SearchResult represents a search result
type SearchResult struct {
	Files   []*model.File   `json:"files"`
	Folders []*model.Folder `json:"folders,omitempty"`
	Total   int             `json:"total"`
}

// Search searches for files and folders
func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	query := r.URL.Query().Get("q")
	if query == "" {
		BadRequest(w, "search query required")
		return
	}

	var folderID *uuid.UUID
	if folderIDStr := r.URL.Query().Get("folder_id"); folderIDStr != "" {
		id, err := uuid.Parse(folderIDStr)
		if err != nil {
			BadRequest(w, "invalid folder_id")
			return
		}
		folderID = &id
	}

	fileType := r.URL.Query().Get("type")

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

	if limit <= 0 || limit > 200 {
		limit = 50
	}

	result := &SearchResult{}
	fileTotal := 0

	// Search files unless type is "folder"
	if fileType != "folder" {
		files, total, err := h.fileRepo.Search(r.Context(), project.ID, query, folderID, limit, offset)
		if err != nil {
			InternalError(w, "failed to search files")
			return
		}
		result.Files = files
		result.Total = total
		fileTotal = total
	}

	// Search folders unless type is "file"
	if fileType != "file" {
		folders, folderTotal, err := h.folderRepo.Search(r.Context(), project.ID, query, folderID, limit, offset)
		if err != nil {
			InternalError(w, "failed to search folders")
			return
		}
		result.Folders = folders
		result.Total = fileTotal + folderTotal
	}

	Success(w, result)
}

// isValidFileName checks if a file name is valid
func isValidFileName(name string) bool {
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
