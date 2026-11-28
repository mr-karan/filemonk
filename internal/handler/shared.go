package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// SharedHandler handles endpoints for resources shared with the current user.
type SharedHandler struct {
	operations  *files.Operations
	shareRepo   *repository.ShareGrantRepository
	tree        *repository.TreeStore
	projectRepo *repository.ProjectRepository
	authorizer  *authorization.Evaluator
}

// NewSharedHandler creates a new SharedHandler
func NewSharedHandler(
	operations *files.Operations,
	shareRepo *repository.ShareGrantRepository,
	tree *repository.TreeStore,
	projectRepo *repository.ProjectRepository,
	authorizer *authorization.Evaluator,
) *SharedHandler {
	return &SharedHandler{
		operations:  operations,
		shareRepo:   shareRepo,
		tree:        tree,
		projectRepo: projectRepo,
		authorizer:  authorizer,
	}
}

// RegisterRoutes registers shared routes
//
// Share routes resolve the target grant themselves because a grantee does not
// pass through /projects/{slug}; the typed evaluator then makes the actual
// permission decision for the resolved folder or file.
func (h *SharedHandler) RegisterRoutes(r, uploads chi.Router) {
	r.Get("/", h.List)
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

// SharedProjectInfo represents project metadata in shared responses
type SharedProjectInfo struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Slug string    `json:"slug"`
}

// SharedFileItem represents a shared file entry
type SharedFileItem struct {
	File       *model.File       `json:"file"`
	Role       model.Role        `json:"role"`
	FolderPath string            `json:"folder_path"`
	Project    SharedProjectInfo `json:"project"`
}

// SharedFolderItem represents a shared folder entry
type SharedFolderItem struct {
	Folder  *model.Folder     `json:"folder"`
	Role    model.Role        `json:"role"`
	Project SharedProjectInfo `json:"project"`
}

// SharedListResponse represents the shared list response
type SharedListResponse struct {
	Files       []*SharedFileItem   `json:"files"`
	Folders     []*SharedFolderItem `json:"folders"`
	FileTotal   int                 `json:"file_total"`
	FolderTotal int                 `json:"folder_total"`
	Limit       int                 `json:"limit"`
	Offset      int                 `json:"offset"`
}

// List lists shared files and folders
func (h *SharedHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	limit, offset := pageParams(r, 50, 100)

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

// GetFolder returns a folder and its contents if shared with the user
func (h *SharedHandler) GetFolder(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	folder, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	if _, err := h.authorizer.ReadSharedFolder(r.Context(), authorization.PrincipalFromUser(user), authorization.FolderResource(folder.ProjectID, folder.ID)); err != nil {
		writeSharedAccessError(w, err, true)
		return
	}

	contents, err := listing.Read(r.Context(), h.tree, folder)
	if err != nil {
		InternalError(w, "failed to list folder contents")
		return
	}

	result := &FolderContents{
		Folder:  folder,
		Folders: contents.Folders,
		Files:   contents.Files,
	}

	Success(w, result)
}

// GetFile returns file metadata if shared with the user
func (h *SharedHandler) GetFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	file, folder, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	if _, err := h.authorizer.RequireShared(r.Context(), authorization.PrincipalFromUser(user), authorization.FileResource(folder.ProjectID, file.ID), authorization.ActionFileRead); err != nil {
		writeSharedAccessError(w, err, true)
		return
	}

	Success(w, file)
}

// DownloadFile downloads a shared file
func (h *SharedHandler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	file, folder, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		NotFound(w, "project not found")
		return
	}

	download, err := h.operations.Download(r.Context(), requestActor(r, files.SharedAccess), project, file.ID, file.Content(), uuid.Nil)
	if err != nil {
		writeSharedAccessError(w, err, true)
		return
	}
	serveDownload(w, r, file, download)
}

func (h *SharedHandler) UploadFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	folder, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}
	actor := requestActor(r, files.SharedAccess)
	_, err := h.operations.AuthorizeUpload(r.Context(), actor, folder.ProjectID, folder.ID)
	if err != nil {
		writeSharedAccessError(w, err, false)
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to resolve project")
		return
	}

	part, header, ok := multipartFile(w, r, h.operations.SharedUploadLimit(r.Context(), folder.ProjectID))
	if !ok {
		return
	}
	defer func() { _ = part.Close() }()

	name, err := sanitizeFilename(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}

	record, err := h.operations.Upload(r.Context(), actor, project, files.Upload{
		FolderID: folder.ID, Name: name, Size: header.Size, MimeType: header.Header.Get("Content-Type"), Body: part,
	}, nil)
	if err != nil {
		writeJSONFileError(w, err, sharedUploadErrors)
		return
	}
	Created(w, record)
}

// CreateSharedFolderRequest is the body of a subfolder creation through a share.
type CreateSharedFolderRequest struct {
	Name string `json:"name"`
}

// CreateFolder creates a subfolder inside a folder shared with the caller.
func (h *SharedHandler) CreateFolder(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	parent, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	var req CreateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	folder, err := h.operations.CreateFolder(r.Context(), actor, parent.ProjectID, &parent.ID, req.Name, nil)
	if err != nil {
		writeJSONFileError(w, err, folderCreateErrors)
		return
	}
	Created(w, folder)
}

// UpdateSharedFileRequest is the body of a rename through a share.
//
// Renaming is all a grant offers: moving a file would take it to a path the
// grant may not cover, and this endpoint has no business deciding what the
// destination is shared with.
type UpdateSharedFileRequest struct {
	Name string `json:"name"`
}

// UpdateFile renames a file shared with the caller.
func (h *SharedHandler) UpdateFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	file, folder, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	var req UpdateSharedFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	file, err := h.operations.ChangeFile(r.Context(), actor, folder.ProjectID, file, repository.FileChanges{Name: &req.Name})
	if err != nil {
		writeJSONFileError(w, err, sharedFileUpdateErrors)
		return
	}
	Success(w, file)
}

// DeleteFile deletes a file shared with the caller.
func (h *SharedHandler) DeleteFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	file, folder, ok := h.sharedFile(w, r)
	if !ok {
		return
	}

	actor := requestActor(r, files.SharedAccess)
	err := h.operations.TrashFile(r.Context(), actor, folder.ProjectID, file)
	if err != nil {
		writeJSONFileError(w, err, fileDeleteErrors)
		return
	}
	NoContent(w)
}

// UpdateSharedFolderRequest is the body of a folder rename through a share.
//
// Name only, deliberately. A move would need a destination parent, and any
// parent the caller could name is either already inside the share — where the
// rename they actually want is simpler — or outside it, which is the one thing
// a grant must never let them reach.
type UpdateSharedFolderRequest struct {
	Name string `json:"name"`
}

// UpdateFolder renames a folder inside a share.
//
// The grant root may be renamed: grants bind to a folder id, not a path, so a
// rename cannot detach the grant, and a grantee who can reorganise the inside
// of a share but not correct the name on the box is being told a distinction
// that means nothing to them.
func (h *SharedHandler) UpdateFolder(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	folder, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	var req UpdateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	actor := requestActor(r, files.SharedAccess)
	folder, err := h.operations.ChangeFolder(r.Context(), actor, folder, repository.FolderChanges{Name: &req.Name})
	if err != nil {
		writeJSONFileError(w, err, sharedFolderUpdateErrors)
		return
	}
	Success(w, folder)
}

// DeleteFolder moves a folder inside a share, and everything under it, to the
// project's trash.
//
// The grant root is refused. Deleting it would destroy the shared resource,
// take the caller's own access with it, and leave them unable to undo either:
// a share role carries no trash permission, so only a project admin can put it
// back. The rule that falls out is the one worth stating plainly — a grantee
// has full authority inside the share and none over the share itself.
func (h *SharedHandler) DeleteFolder(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	folder, ok := h.sharedFolder(w, r)
	if !ok {
		return
	}

	actor := requestActor(r, files.SharedAccess)
	err := h.operations.TrashFolder(r.Context(), actor, folder)
	if err != nil {
		writeJSONFileError(w, err, folderDeleteErrors)
		return
	}
	NoContent(w)
}

func (h *SharedHandler) sharedFolder(w http.ResponseWriter, r *http.Request) (*model.Folder, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return nil, false
	}

	folder, err := h.tree.GetFolder(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return nil, false
	}
	if folder == nil {
		NotFound(w, "folder not found")
		return nil, false
	}

	return folder, true
}

func (h *SharedHandler) sharedFile(w http.ResponseWriter, r *http.Request) (*model.File, *model.Folder, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return nil, nil, false
	}

	file, err := h.tree.GetFile(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get file")
		return nil, nil, false
	}
	if file == nil {
		NotFound(w, "file not found")
		return nil, nil, false
	}

	folder, err := h.tree.GetFolder(r.Context(), file.FolderID)
	if err != nil || folder == nil {
		NotFound(w, "file not found")
		return nil, nil, false
	}

	return file, folder, true
}

func writeSharedAccessError(w http.ResponseWriter, err error, read bool) {
	switch {
	case !authorization.IsDenied(err):
		InternalError(w, "authorization unavailable")
	case read:
		NotFound(w, "resource not found")
	default:
		Forbidden(w, "access denied")
	}
}
