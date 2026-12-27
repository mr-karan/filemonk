package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type SharedHandler struct {
	operations  *files.Operations
	shareRepo   *repository.ShareGrantRepository
	tree        *repository.TreeStore
	projectRepo *repository.ProjectRepository
}

func NewSharedHandler(
	operations *files.Operations,
	shareRepo *repository.ShareGrantRepository,
	tree *repository.TreeStore,
	projectRepo *repository.ProjectRepository,
) *SharedHandler {
	return &SharedHandler{
		operations:  operations,
		shareRepo:   shareRepo,
		tree:        tree,
		projectRepo: projectRepo,
	}
}

// RegisterRoutes resolves grants directly because grantees bypass /projects/{slug}.
func (h *SharedHandler) RegisterRoutes(r, uploads chi.Router, renderZIPError ZIPErrorRenderer) {
	r.Get("/", h.List)
	r.Get("/download-zip", SelectionZIP(h.operations, files.SharedAccess, renderZIPError))
	r.Get("/files/{id}", h.GetFile)
	r.Get("/files/{id}/download", h.DownloadFile)
	r.Get("/folders/{id}", h.GetFolder)

	uploads.Post("/folders/{id}/files", h.UploadFile)
	r.Post("/folders/{id}/folders", h.CreateFolder)
	r.Patch("/files/{id}", h.UpdateFile)
	r.Delete("/files/{id}", h.DeleteFile)
	r.Patch("/folders/{id}", h.UpdateFolder)
	r.Delete("/folders/{id}", h.DeleteFolder)
}

type SharedProjectInfo struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Slug string    `json:"slug"`
}

type SharedFileItem struct {
	File       *model.File       `json:"file"`
	Role       model.Role        `json:"role"`
	FolderPath string            `json:"folder_path"`
	Project    SharedProjectInfo `json:"project"`
}

type SharedFolderItem struct {
	Folder  *model.Folder     `json:"folder"`
	Role    model.Role        `json:"role"`
	Project SharedProjectInfo `json:"project"`
}

type SharedListResponse struct {
	Files       []*SharedFileItem   `json:"files"`
	Folders     []*SharedFolderItem `json:"folders"`
	FileTotal   int                 `json:"file_total"`
	FolderTotal int                 `json:"folder_total"`
	Limit       int                 `json:"limit"`
	Offset      int                 `json:"offset"`
}

func (h *SharedHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.User(r.Context())

	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}

	sharedFiles, fileTotal, err := h.shareRepo.ListSharedFiles(r.Context(), user.ID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list shared files")
		return
	}

	sharedFolders, folderTotal, err := h.shareRepo.ListSharedFolders(r.Context(), user.ID, limit, offset)
	if err != nil {
		InternalError(w, "failed to list shared folders")
		return
	}

	files := make([]*SharedFileItem, 0, len(sharedFiles))
	for _, item := range sharedFiles {
		files = append(files, &SharedFileItem{
			File:       item.File,
			Role:       item.Role,
			FolderPath: item.FolderPath,
			Project: SharedProjectInfo{
				ID:   item.ProjectID,
				Name: item.ProjectName,
				Slug: item.ProjectSlug,
			},
		})
	}

	folders := make([]*SharedFolderItem, 0, len(sharedFolders))
	for _, item := range sharedFolders {
		folders = append(folders, &SharedFolderItem{
			Folder: item.Folder,
			Role:   item.Role,
			Project: SharedProjectInfo{
				ID:   item.ProjectID,
				Name: item.ProjectName,
				Slug: item.ProjectSlug,
			},
		})
	}

	Success(w, &SharedListResponse{
		Files:       files,
		Folders:     folders,
		FileTotal:   fileTotal,
		FolderTotal: folderTotal,
		Limit:       limit,
		Offset:      offset,
	})
}

func (h *SharedHandler) GetFolder(w http.ResponseWriter, r *http.Request) {
	page, ok := listingPage(w, r)
	if !ok {
		return
	}
	folder, project, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	contents, err := h.operations.ReadFolderPage(r.Context(), requestActor(r, files.SharedAccess), project, folder, page)
	if err != nil {
		writeSharedReadError(w, err, "failed to list folder contents")
		return
	}

	Success(w, folderContents(folder, contents, page))
}

func (h *SharedHandler) GetFile(w http.ResponseWriter, r *http.Request) {
	result, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	if err := h.operations.ReadFile(r.Context(), requestActor(r, files.SharedAccess), result.Project, result.File.ID); err != nil {
		writeSharedReadError(w, err, "failed to get file")
		return
	}

	Success(w, result.File)
}

func (h *SharedHandler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	result, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	download, err := h.operations.Download(r.Context(), requestActor(r, files.SharedAccess), result.Project, result.File, result.FolderPath)
	if err != nil {
		writeSharedReadError(w, err, "failed to get file")
		return
	}
	serveDownload(w, r, result.File, download, apiDownload)
}

func (h *SharedHandler) UploadFile(w http.ResponseWriter, r *http.Request) {
	folder, project, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}
	actor := requestActor(r, files.SharedAccess)
	_, err := h.operations.AuthorizeUpload(r.Context(), actor, folder.ProjectID, folder.ID)
	if err != nil {
		writeJSONFileError(w, err, "authorization unavailable")
		return
	}

	part, header, ok := multipartFile(w, r, h.operations.SharedUploadLimit(r.Context(), folder.ProjectID))
	if !ok {
		return
	}
	defer func() { _ = part.Close() }()

	name, err := files.SanitizeUploadName(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}

	record, err := h.operations.Upload(r.Context(), actor, project, files.Upload{
		FolderID: folder.ID, Name: name, Size: header.Size, MimeType: header.Header.Get("Content-Type"), Body: part,
	})
	countUpload(r, "multipart", record, err)
	if err != nil {
		writeJSONFileError(w, err, "failed to upload file")
		return
	}
	Created(w, record)
}

type CreateSharedFolderRequest struct {
	Name string `json:"name"`
}

func (h *SharedHandler) CreateFolder(w http.ResponseWriter, r *http.Request) {
	parent, project, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	var req CreateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	folder, err := h.operations.CreateFolder(r.Context(), actor, project, &parent.ID, req.Name, nil)
	if err != nil {
		writeJSONFileError(w, err, "failed to create folder")
		return
	}
	Created(w, folder)
}

// UpdateSharedFileRequest allows renaming only. Moving could take a file outside
// the grant.
type UpdateSharedFileRequest struct {
	Name string `json:"name"`
}

func (h *SharedHandler) UpdateFile(w http.ResponseWriter, r *http.Request) {
	result, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	var req UpdateSharedFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	file, err := h.operations.ChangeFile(r.Context(), actor, result.Project, result.File, repository.FileChanges{Name: &req.Name})
	if err != nil {
		writeJSONFileError(w, err, "failed to update file")
		return
	}
	Success(w, file)
}

func (h *SharedHandler) DeleteFile(w http.ResponseWriter, r *http.Request) {
	result, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	actor := requestActor(r, files.SharedAccess)
	err := h.operations.TrashFile(r.Context(), actor, result.Project, result.File)
	if err != nil {
		writeJSONFileError(w, err, "failed to delete file")
		return
	}
	NoContent(w)
}

// UpdateSharedFolderRequest allows renaming only. Moving could take a folder
// outside the grant.
type UpdateSharedFolderRequest struct {
	Name string `json:"name"`
}

// UpdateFolder can rename the grant root because grants bind to folder IDs.
func (h *SharedHandler) UpdateFolder(w http.ResponseWriter, r *http.Request) {
	folder, project, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	var req UpdateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	folder, err := h.operations.ChangeFolder(r.Context(), actor, project, folder, repository.FolderChanges{Name: &req.Name})
	if err != nil {
		writeJSONFileError(w, err, "failed to update folder")
		return
	}
	Success(w, folder)
}

// DeleteFolder refuses the grant root because deleting it would revoke the caller's
// access and only a project administrator could restore it.
func (h *SharedHandler) DeleteFolder(w http.ResponseWriter, r *http.Request) {
	folder, project, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	actor := requestActor(r, files.SharedAccess)
	err := h.operations.TrashFolder(r.Context(), actor, project, folder)
	if err != nil {
		writeJSONFileError(w, err, "failed to delete folder")
		return
	}
	NoContent(w)
}

func (h *SharedHandler) sharedFolder(w http.ResponseWriter, r *http.Request) (*model.Folder, *model.Project, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return nil, nil, false
	}
	folder, err := h.tree.GetFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return nil, nil, false
	}
	if folder == nil {
		NotFound(w, "folder not found")
		return nil, nil, false
	}
	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil {
		InternalError(w, "failed to get project")
		return nil, nil, false
	}
	if project == nil {
		NotFound(w, "project not found")
		return nil, nil, false
	}
	return folder, project, true
}

func (h *SharedHandler) sharedFile(w http.ResponseWriter, r *http.Request) (*repository.FileWithProject, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return nil, false
	}
	result, err := h.tree.GetFileWithProject(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get file")
		return nil, false
	}
	if result == nil {
		NotFound(w, "file not found")
		return nil, false
	}
	return result, true
}

func writeSharedReadError(w http.ResponseWriter, err error, fallback string) {
	if authorization.IsDenied(err) {
		NotFound(w, "resource not found")
		return
	}
	writeJSONFileError(w, err, fallback)
}
