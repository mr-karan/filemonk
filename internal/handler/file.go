package handler

import (
	"context"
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
	Name       *string     `json:"name,omitempty"`
	FolderID   *uuid.UUID  `json:"folder_id,omitempty"`
	FolderPath *string     `json:"folder_path,omitempty"`
	Metadata   model.JSONB `json:"metadata,omitempty"`
	TTLDays    *int        `json:"ttl_days,omitempty"`
	ExpiresAt  *time.Time  `json:"expires_at,omitempty"`
	ClearTTL   bool        `json:"clear_ttl,omitempty"`
}

// Update needs only the permissions for the fields that the request sends.
func (h *FileHandler) Update(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	var req UpdateFileRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.FolderID != nil && req.FolderPath != nil {
		conflictingParameters(w, "send folder_id or folder_path, not both")
		return
	}
	actor, folderPath := requestActor(r, files.ProjectAccess), ""
	if req.FolderPath != nil {
		folder, err := h.operations.FindFolder(r.Context(), actor, project, *req.FolderPath)
		if err != nil {
			writeJSONFileError(w, err, "failed to get folder")
			return
		}
		req.FolderID, folderPath = &folder.ID, folder.Path
	}

	updated, err := h.operations.ChangeFileAt(r.Context(), actor, project, file.File, addressedParent(r, file), repository.FileChanges{
		Name: req.Name, FolderID: req.FolderID, FolderPath: folderPath, Metadata: req.Metadata,
		TTLDays: req.TTLDays, ExpiresAt: req.ExpiresAt, ClearTTL: req.ClearTTL,
	})
	if err != nil {
		writeJSONFileError(w, err, "failed to update file")
		return
	}
	Success(w, h.withPath(r.Context(), project, updated))
}

// addressedParent is empty for a file named by ID, which may move while the
// request runs.
func addressedParent(r *http.Request, file *repository.FileWithPath) string {
	if chi.URLParam(r, "id") != "" {
		return ""
	}
	return file.FolderPath
}

// Delete moves a file to the trash. Its object stays available for restore until
// the retention sweep removes it.
func (h *FileHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	file, ok := h.projectFile(w, r, project)
	if !ok {
		return
	}

	if err := h.operations.TrashFileAt(r.Context(), requestActor(r, files.ProjectAccess), project, file.File, addressedParent(r, file)); err != nil {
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

// projectFile finds the file by the ID in the URL, or by ?path= on a route
// without one.
func (h *FileHandler) projectFile(w http.ResponseWriter, r *http.Request, project *model.Project) (*repository.FileWithPath, bool) {
	rawID := chi.URLParam(r, "id")
	if rawID == "" {
		rawPath, ok := queryPath(w, r)
		if !ok {
			return nil, false
		}
		file, err := h.operations.FindFile(r.Context(), requestActor(r, files.ProjectAccess), project, rawPath)
		if err != nil {
			writeJSONFileError(w, err, "failed to get file")
			return nil, false
		}
		return file, true
	}
	id, err := uuid.Parse(rawID)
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
	tree       *repository.TreeStore
	operations *files.Operations
}

func NewSearchHandler(operations *files.Operations, tree *repository.TreeStore) *SearchHandler {
	return &SearchHandler{tree: tree, operations: operations}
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
	if query := r.URL.Query(); query.Has("folder_path") {
		if filters.FolderID != nil {
			conflictingParameters(w, "send folder_id or folder_path, not both")
			return
		}
		folder, err := h.operations.FindFolder(r.Context(), requestActor(r, files.ProjectAccess), project, query.Get("folder_path"))
		if err != nil {
			writeJSONFileError(w, err, "failed to get folder")
			return
		}
		filters.FolderID = &folder.ID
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
