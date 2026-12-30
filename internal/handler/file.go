package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/search"
)

type FileHandler struct {
	tree       *repository.TreeStore
	auditRepo  *repository.AuditRepository
	operations *files.Operations
}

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

// fileReply adds the file's path from the project root. Path is absent in
// shared replies, and if the folder could not be read after a change that
// already succeeded.
type fileReply struct {
	*model.File
	Path string `json:"path,omitempty"`
}

func newFileReply(file *model.File, folderPath string) fileReply {
	return fileReply{File: file, Path: path.Join(folderPath, file.Name)}
}

func (h *FileHandler) withPath(ctx context.Context, project *model.Project, file *model.File) fileReply {
	folder, err := h.tree.GetProjectFolder(ctx, file.FolderID, project.ID)
	if err != nil || folder == nil {
		return fileReply{File: file}
	}
	return newFileReply(file, folder.Path)
}

func (h *FileHandler) Get(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	if err := h.operations.ReadFile(r.Context(), requestActor(r, files.ProjectAccess), project, file.ID); err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return
	}
	Success(w, newFileReply(file.File, file.FolderPath))
}

func (h *FileHandler) Activity(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	limit, offset, ok := pageParams(w, r, 20, 200)
	if !ok {
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	filter := repository.AuditQuery{ProjectID: &project.ID,
		ResourceType:           func() *string { s := "file"; return &s }(),
		ResourceID:             &file.ID,
		Limit:                  limit,
		Offset:                 offset,
		IncludePersonalDetails: user != nil && project.PersonalOwnerID != nil && *project.PersonalOwnerID == user.ID,
	}

	logs, total, err := h.auditRepo.List(r.Context(), filter)
	if err != nil {
		InternalError(w, "failed to list activity")
		return
	}

	List(w, logs, &Page{Total: total, Limit: limit, Offset: offset})
}

type UpdateFileRequest struct {
	Name      *string     `json:"name,omitempty"`
	FolderID  *uuid.UUID  `json:"folder_id,omitempty"`
	Metadata  model.JSONB `json:"metadata,omitempty"`
	TTLDays   *int        `json:"ttl_days,omitempty"`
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
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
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

	updated, err := h.operations.ChangeFile(r.Context(), requestActor(r, files.ProjectAccess), project, file.File, repository.FileChanges{
		Name: req.Name, FolderID: req.FolderID, Metadata: req.Metadata,
		TTLDays: req.TTLDays, ExpiresAt: req.ExpiresAt, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, "failed to update file")
		return
	}
	Success(w, h.withPath(r.Context(), project, updated))
}

func validFileUpdateForMode(req UpdateFileRequest, mode fileUpdateMode) bool {
	hasExpiryChange := req.TTLDays != nil || req.ExpiresAt != nil || req.ClearTTL
	switch mode {
	case fileUpdateName:
		return req.Name != nil && req.FolderID == nil && req.Metadata == nil && !hasExpiryChange
	case fileUpdateMove:
		return req.Name == nil && req.FolderID != nil && req.Metadata == nil && !hasExpiryChange
	case fileUpdateMetadata:
		return req.Name == nil && req.FolderID == nil && (req.Metadata != nil || hasExpiryChange)
	case fileUpdateAll:
		return req.Name != nil || req.FolderID != nil || req.Metadata != nil || hasExpiryChange
	default:
		return false
	}
}

// Delete moves a file to the trash. Its object stays available for restore until
// the retention sweep removes it.
func (h *FileHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	if err := h.operations.TrashFile(r.Context(), requestActor(r, files.ProjectAccess), project, file.File); err != nil {
		writeJSONFileError(w, err, "failed to delete file")
		return
	}
	NoContent(w)
}

func (h *FileHandler) Download(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	download, err := h.operations.Download(r.Context(), requestActor(r, files.ProjectAccess), project, file.File, file.FolderPath)
	if err != nil {
		writeJSONFileError(w, err, "failed to get file")
		return
	}
	serveDownload(w, r, file.File, download, apiDownload)
}

func (h *FileHandler) projectFile(w http.ResponseWriter, r *http.Request, project *model.Project) (*repository.FileWithPath, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return nil, false
	}
	file, err := h.tree.GetProjectFileWithPath(r.Context(), id, project.ID)
	if err != nil {
		InternalError(w, "failed to get file")
		return nil, false
	}
	if file == nil {
		NotFound(w, "file")
		return nil, false
	}
	return file, true
}

type SearchResults struct {
	Files   []fileReply     `json:"files"`
	Folders []*model.Folder `json:"folders"`
}

type SearchHandler struct {
	tree *repository.TreeStore
}

func NewSearchHandler(tree *repository.TreeStore) *SearchHandler {
	return &SearchHandler{
		tree: tree,
	}
}

// Uploaders lists the people with live files in the project. The search
// filter panel loads it when opened, so folder views never pay for the scan.
func (h *SearchHandler) Uploaders(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	uploaders, err := h.tree.SearchUploaders(r.Context(), project.ID)
	if err != nil {
		InternalError(w, "failed to list uploaders")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	List(w, uploaders, nil)
}

func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	filters, err := search.Parse(r.URL.Query())
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	if !filters.Active {
		BadRequest(w, "provide a name query or search filter")
		return
	}
	result, err := h.tree.SearchProject(r.Context(), project.ID, filters.SearchQuery)
	if err != nil {
		InternalError(w, "failed to search project")
		return
	}
	folderIDs := make([]uuid.UUID, len(result.Files))
	for i, file := range result.Files {
		folderIDs[i] = file.FolderID
	}
	parents, err := h.tree.GetFolders(r.Context(), folderIDs)
	if err != nil {
		InternalError(w, "failed to search project")
		return
	}
	found := SearchResults{Files: make([]fileReply, len(result.Files)), Folders: result.Folders}
	for i, file := range result.Files {
		if parent := parents[file.FolderID]; parent != nil {
			found.Files[i] = newFileReply(file, parent.Path)
		} else {
			found.Files[i] = fileReply{File: file}
		}
	}
	SuccessPage(w, found, &Page{Total: result.Total, Limit: filters.PageSize, Offset: filters.Offset})
}
