package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

// SharedHandler handles endpoints for resources shared with the current user.
type SharedHandler struct {
	shareRepo      *repository.ShareGrantRepository
	fileRepo       *repository.FileRepository
	folderRepo     *repository.FolderRepository
	projectRepo    *repository.ProjectRepository
	storageManager *storage.Manager
	auditService   *service.AuditService
	trashRepo      *repository.TrashRepository
	// limits resolves the ceiling and the retention default in force for the
	// project, which a team may have set lower than the instance.
	limits     *service.LimitsService
	settings   *service.SettingsService
	authorizer *authorization.Evaluator
}

// NewSharedHandler creates a new SharedHandler
func NewSharedHandler(
	shareRepo *repository.ShareGrantRepository,
	fileRepo *repository.FileRepository,
	folderRepo *repository.FolderRepository,
	projectRepo *repository.ProjectRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	trashRepo *repository.TrashRepository,
	limits *service.LimitsService,
	settings *service.SettingsService,
	authorizer *authorization.Evaluator,
) *SharedHandler {
	return &SharedHandler{
		shareRepo:      shareRepo,
		fileRepo:       fileRepo,
		folderRepo:     folderRepo,
		projectRepo:    projectRepo,
		storageManager: storageManager,
		auditService:   auditService,
		trashRepo:      trashRepo,
		limits:         limits,
		settings:       settings,
		authorizer:     authorizer,
	}
}

// RegisterRoutes registers shared routes
//
// Share routes resolve the target grant themselves because a grantee does not
// pass through /projects/{slug}; the typed evaluator then makes the actual
// permission decision for the resolved folder or file.
func (h *SharedHandler) RegisterRoutes(r chi.Router) {
	r.Get("/", h.List)
	r.Get("/files/{id}", h.GetFile)
	r.Get("/files/{id}/download", h.DownloadFile)
	r.Get("/folders/{id}", h.GetFolder)

	r.Post("/folders/{id}/files", h.UploadFile)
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

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 || limit > 100 {
		limit = 50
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

// GetFolder returns a folder and its contents if shared with the user
func (h *SharedHandler) GetFolder(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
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
	if folder == nil {
		NotFound(w, "folder not found")
		return
	}

	role, ok, err := h.shareRepo.GetMaxRoleForFolderPath(r.Context(), user.ID, folder.ProjectID, folder.Path)
	if err != nil {
		InternalError(w, "failed to check share access")
		return
	}
	if !ok {
		Forbidden(w, "access denied")
		return
	}
	_ = role
	if !h.authorize(w, r, user, authorization.ActionFolderRead, authorization.FolderResource(folder.ProjectID, folder.ID)) {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileRead, authorization.FolderResource(folder.ProjectID, folder.ID)) {
		return
	}

	folders, err := h.folderRepo.ListByParent(r.Context(), folder.ProjectID, &folder.ID)
	if err != nil {
		InternalError(w, "failed to list folders")
		return
	}

	files, err := h.fileRepo.ListByFolder(r.Context(), folder.ID)
	if err != nil {
		InternalError(w, "failed to list files")
		return
	}

	result := &FolderContents{
		Folder:  folder,
		Folders: folders,
		Files:   files,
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

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.fileRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	folder, err := h.folderRepo.GetByID(r.Context(), file.FolderID)
	if err != nil || folder == nil {
		NotFound(w, "file not found")
		return
	}

	_, ok, err := h.getFileShareRole(r.Context(), user.ID, file, folder)
	if err != nil {
		InternalError(w, "failed to check share access")
		return
	}
	if !ok {
		Forbidden(w, "access denied")
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileRead, authorization.FileResource(folder.ProjectID, file.ID)) {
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

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}

	file, err := h.fileRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get file")
		return
	}
	if file == nil {
		NotFound(w, "file not found")
		return
	}

	folder, err := h.folderRepo.GetByID(r.Context(), file.FolderID)
	if err != nil || folder == nil {
		NotFound(w, "file not found")
		return
	}

	_, ok, err := h.getFileShareRole(r.Context(), user.ID, file, folder)
	if err != nil {
		InternalError(w, "failed to check share access")
		return
	}
	if !ok {
		Forbidden(w, "access denied")
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileDownload, authorization.FileResource(folder.ProjectID, file.ID)) {
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		NotFound(w, "project not found")
		return
	}

	backend := h.storageManager.GetBackendForProject(project)
	logDownload := func(metadata model.JSONB) {
		h.auditService.Log(r.Context(), &service.AuditEntry{UserID: &user.ID, Action: "file.download", ResourceType: "file", ResourceID: file.ID, ProjectID: project.ID, Metadata: metadata})
	}
	if serveArchive(w, r, file, backend, func(entry string) bool {
		logDownload(model.JSONB{"name": file.Name, "shared": true, "entry_path": entry})
		return true
	}) {
		return
	}
	logDownload(model.JSONB{"name": file.Name, "shared": true})
	redirectOrStream(w, r, backend, file)
}

// serveFileDownload streams a file while preserving ServeContent's range and
// conditional-request handling. Storage readers used here must be seekable.
func serveFileDownload(w http.ResponseWriter, r *http.Request, file *model.File, reader io.ReadCloser) {
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", file.MimeType)
	w.Header().Set("Content-Disposition", storage.AttachmentDisposition(file.Name))
	w.Header().Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))

	seeker, ok := reader.(io.ReadSeeker)
	if !ok {
		// S3 response bodies are sequential streams. Normal downloads use a
		// presigned redirect, but same-origin bounded previews deliberately proxy
		// through this handler and do not require range seeking.
		if r.URL.Query().Get("preview") == "1" {
			if _, err := io.Copy(w, reader); err != nil {
				return
			}
			return
		}
		InternalError(w, "storage backend returned a non-seekable file")
		return
	}

	http.ServeContent(w, r, file.Name, file.UpdatedAt, seeker)
}

// maxUploadBytes is the ceiling for one upload through a share grant.
//
// It used to be a fixed 2 GiB, which meant the instance setting an
// administrator can see on the settings page — described there as "largest
// single upload accepted" — did not apply here at all. Setting it to 1 MiB
// still let 2 GiB through this door, and raising it to 10 GiB still refused
// anything over 2. A limit that only holds on some of the ways in is not a
// limit.
//
// The fixed value survives as the ceiling for "unlimited", because this path
// is reachable by anyone holding a grant and something has to bound it.
func (h *SharedHandler) maxUploadBytes(ctx context.Context, projectID uuid.UUID) int64 {
	configured := h.limits.ForProject(ctx, projectID).MaxFileSizeBytes
	if configured <= 0 || configured > absoluteSharedUploadCeiling {
		return absoluteSharedUploadCeiling
	}
	return configured
}

const absoluteSharedUploadCeiling = 2 << 30 // 2 GiB

// UploadFile stores a file in a folder shared with the caller.
func (h *SharedHandler) UploadFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	folder, role, ok := h.sharedFolder(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileUpload, authorization.FolderResource(folder.ProjectID, folder.ID)) {
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to resolve project")
		return
	}

	maxUpload := h.maxUploadBytes(r.Context(), folder.ProjectID)
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+1<<20)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		BadRequest(w, "invalid upload")
		return
	}

	part, header, err := r.FormFile("file")
	if err != nil {
		BadRequest(w, "file is required")
		return
	}
	defer func() { _ = part.Close() }()

	if header.Size > maxUpload {
		Error(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}

	name, err := sanitizeFilename(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}
	policy := h.settings.UploadPolicy()
	if !policy.Allows(name) {
		FileTypeNotAllowed(w, name, policy)
		return
	}

	fileID := uuid.New()
	storageKey := buildStorageKey(project.ID, folder.Path, fileID.String(), name)

	hasher := sha256.New()
	backend := h.storageManager.GetBackendForProject(project)

	if err := backend.Put(r.Context(), storageKey, io.TeeReader(part, hasher), header.Size, header.Header.Get("Content-Type")); err != nil {
		InternalError(w, "failed to store file")
		return
	}

	record := &model.File{
		ID:             fileID,
		FolderID:       folder.ID,
		Name:           name,
		SizeBytes:      header.Size,
		MimeType:       header.Header.Get("Content-Type"),
		StorageKey:     storageKey,
		ChecksumSHA256: hex.EncodeToString(hasher.Sum(nil)),
		Metadata:       model.JSONB{"uploaded_via": "share_grant"},
		UploadedBy:     user.ID,
		// The folder's retention applies to whatever lands in it. A share is
		// not a way around a project's lifetime policy.
		ExpiresAt: h.limits.ExpiresAt(r.Context(), folder.ProjectID, folder.ID, nil),
	}

	// Quota is decided under a lock on the project rather than by reading the
	// total first: concurrent uploads that each read the same "used" figure
	// would each conclude there was room. This path is reachable by people who
	// are not members of the project paying for the storage.
	//
	// The destination is re-checked inside that transaction too. The body
	// arrives between the permission check above and this write, and the caller
	// decides how long that takes, so a folder moved out of the share meanwhile
	// would otherwise still receive the upload.
	if err := h.projectRepo.CreateFileWithinQuotaChecked(r.Context(), project.ID, record, h.fileRepo,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileUpload)); err != nil {
		// Don't leave an orphaned object behind if the row can't be written.
		_ = backend.Delete(context.Background(), storageKey)

		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}

		switch {
		case errors.Is(err, repository.ErrQuotaExceeded):
			Error(w, http.StatusInsufficientStorage, "storage quota exceeded")
		case isDuplicateError(err):
			Conflict(w, "a file with that name already exists")
		default:
			InternalError(w, "failed to record upload")
		}
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.upload",
		ResourceType: "file",
		ResourceID:   record.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": record.Name, "size_bytes": record.SizeBytes, "shared": true, "role": role},
	})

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

	parent, role, ok := h.sharedFolder(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFolderCreate, authorization.FolderResource(parent.ProjectID, parent.ID)) {
		return
	}

	var req CreateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if !isValidFolderName(req.Name) {
		BadRequest(w, "invalid folder name")
		return
	}

	// Created under the shared folder, so the new folder's path sits beneath
	// the grant and is covered by it. Nothing here lets the caller choose a
	// parent, which is what would let them write outside the share.
	folder := &model.Folder{
		ProjectID: parent.ProjectID,
		ParentID:  &parent.ID,
		Name:      req.Name,
		CreatedBy: user.ID,
	}

	// Checked against the parent inside the create transaction: the parent can
	// move out of the share between the decision above and this write, and a
	// folder created under it then sits outside the grant that allowed it.
	if err := h.folderRepo.CreateWithin(r.Context(), folder,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderCreate)); err != nil {
		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}
		if isDuplicateError(err) {
			Conflict(w, "folder with this name already exists")
			return
		}
		InternalError(w, "failed to create folder")
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "folder.create",
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    folder.ProjectID,
		Metadata:     model.JSONB{"name": folder.Name, "path": folder.Path, "shared": true, "role": role},
	})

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

	file, folder, role, ok := h.sharedFile(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileRename, authorization.FileResource(folder.ProjectID, file.ID)) {
		return
	}

	var req UpdateSharedFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if !isValidFileName(req.Name) {
		BadRequest(w, "invalid file name")
		return
	}
	if req.Name != file.Name {
		policy := h.settings.UploadPolicy()
		if !policy.Allows(req.Name) {
			FileTypeNotAllowed(w, req.Name, policy)
			return
		}
	}

	oldName := file.Name

	// RenameWithin, not Update: Update writes back the folder, metadata and
	// expiry its caller loaded, so a file moved out of the share since this
	// request arrived would be dragged back into it by a stale folder_id. The
	// check re-settles authorization inside the transaction, with the file row
	// and the folder advisory lock both held.
	updatedAt, err := h.fileRepo.RenameWithin(
		r.Context(), folder.ProjectID, file.ID, req.Name,
		h.authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileRename),
	)
	if err != nil {
		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}
		if isDuplicateError(err) {
			Conflict(w, "file with this name already exists")
			return
		}
		InternalError(w, "failed to update file")
		return
	}

	file.Name = req.Name
	file.UpdatedAt = updatedAt

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.rename",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    folder.ProjectID,
		Metadata:     model.JSONB{"old_name": oldName, "new_name": file.Name, "shared": true, "role": role},
	})

	Success(w, file)
}

// DeleteFile deletes a file shared with the caller.
func (h *SharedHandler) DeleteFile(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}

	file, folder, role, ok := h.sharedFile(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(folder.ProjectID, file.ID)) {
		return
	}

	project, err := h.projectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil || project == nil {
		InternalError(w, "failed to resolve project")
		return
	}

	// Goes to the trash, like every other delete. This path destroyed the row
	// and the object outright, so the same file was recoverable when a project
	// member removed it and gone forever when a collaborator did — with nothing
	// distinguishing the two acts to the person performing them.
	//
	// Checked, for the reason the folder delete is: the grant that allows this
	// reaches the file through its folder, and either can move between the
	// decision above and the write.
	if err := h.trashRepo.TrashFileChecked(r.Context(), project.ID, file.ID, user.ID,
		h.authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileDelete)); err != nil {
		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "file not found")
			return
		}
		InternalError(w, "failed to delete file")
		return
	}

	// After the trash, not before: the name and size are already in hand, and
	// the check inside the transaction can refuse this call after every earlier
	// check has passed, so logging first would record deletes that never were.
	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "file.delete",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes, "shared": true, "role": role},
	})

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

	folder, role, ok := h.sharedFolder(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFolderRename, authorization.FolderResource(folder.ProjectID, folder.ID)) {
		return
	}

	// The project root carries the whole project's tree and is not a thing a
	// grantee renames, even when the grant sits on it.
	if folder.Path == "/" {
		Forbidden(w, "the project root cannot be renamed")
		return
	}

	var req UpdateSharedFolderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	if !isValidFolderName(req.Name) {
		BadRequest(w, "invalid folder name")
		return
	}

	oldName := folder.Name
	oldPath := folder.Path

	// RenameWithin, not Relocate: Relocate writes back the parent and retention
	// its caller loaded, which would revert a concurrent move or retention edit.
	//
	// The check re-runs this request's authorization inside the transaction. The
	// grant that allows this rename covers a subtree, and the decision above was
	// made before the body was even read, so it describes a tree that may have
	// moved since. One transaction covers the folder and every descendant path.
	newPath, updatedAt, err := h.folderRepo.RenameWithin(
		r.Context(), folder.ProjectID, folder.ID, req.Name,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderRename),
	)
	if err != nil {
		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}
		if isDuplicateError(err) {
			Conflict(w, "folder with this name already exists")
			return
		}
		InternalError(w, "failed to update folder")
		return
	}

	folder.Name = req.Name
	folder.Path = newPath
	folder.UpdatedAt = updatedAt

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "folder.rename",
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    folder.ProjectID,
		Metadata:     model.JSONB{"old_name": oldName, "new_name": folder.Name, "old_path": oldPath, "new_path": folder.Path, "shared": true, "role": role},
	})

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

	folder, role, ok := h.sharedFolder(w, r, user)
	if !ok {
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFolderDelete, authorization.FolderResource(folder.ProjectID, folder.ID)) {
		return
	}

	// Both rules run inside the trash transaction, under its lock. Either fact
	// they turn on can change after this request arrived: the folder can be
	// moved out of the grant, and a separately granted folder can be moved into
	// the subtree that is about to go.
	//
	// The audit entry follows the trash rather than preceding it, unlike the
	// file handlers: the name and path it needs are already in hand, and this
	// call can be refused from inside the transaction, so logging first would
	// record deletes that never happened.
	if err := h.trashRepo.TrashFolderChecked(r.Context(), folder.ProjectID, folder.ID, user.ID, FolderDeleteCheck(h.authorizer, user)); err != nil {
		var denied *authorization.DeniedError
		if errors.As(err, &denied) {
			Forbidden(w, "access denied")
			return
		}
		if errors.Is(err, ErrFolderIsGrantRoot) {
			Forbidden(w, "a folder shared with you cannot be deleted; ask its owner")
			return
		}
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "folder not found")
			return
		}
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
		ProjectID:    folder.ProjectID,
		Metadata:     model.JSONB{"name": folder.Name, "path": folder.Path, "shared": true, "role": role},
	})

	NoContent(w)
}

// ErrFolderIsGrantRoot means the delete would take a folder that was shared
// with the caller in its own right.
var ErrFolderIsGrantRoot = errors.New("folder is a grant root for this caller")

// FolderDeleteCheck is the rule for deleting a folder, run inside the trash
// transaction. It belongs to every surface that can reach a folder through a
// share grant, not just the /shared endpoints: WebDAV authorizes against the
// same union of project and share permissions.
//
// Two parts. The caller must still hold folder.delete on the folder, resolved
// under the mutation's lock. Then, if that authority came from a share rather
// than from the project, the subtree about to be trashed must not contain
// anything shared with them directly.
//
// The project-scope test is what keeps the second part from firing on a member
// who happens to also hold a grant. Resolving the project resource passes no
// resource id, and both share branches of the query require one, so what comes
// back is project authority alone. Someone with folder.delete over the whole
// project is not a grantee being told what they may not do to the thing that
// was shared with them; they could delete the folder through the REST route
// regardless.
func FolderDeleteCheck(authorizer *authorization.Evaluator, user *model.User) repository.FolderMutationCheck {
	authorized := authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderDelete)

	return func(ctx context.Context, folder repository.FolderSnapshot, access repository.TxAccess) error {
		if err := authorized(ctx, folder, access); err != nil {
			return err
		}

		projectAccess, err := access.EffectiveAccess(ctx, user.ID, folder.ProjectID, string(authorization.ResourceProject), nil)
		if err != nil {
			return fmt.Errorf("resolve project access: %w", err)
		}
		principal := middleware.PrincipalFromUser(user)
		if authorization.DecideFrom(principal, authorization.ActionFolderDelete, projectAccess).Allow || principal.IsInstanceAdmin {
			return nil
		}

		hasGrantRoot, err := access.SubtreeHasGrantRoot(ctx, user.ID, folder.ProjectID, folder.Path)
		if err != nil {
			return fmt.Errorf("check subtree grant roots: %w", err)
		}
		if hasGrantRoot {
			return ErrFolderIsGrantRoot
		}
		return nil
	}
}

// sharedFolder resolves the folder named by the {id} URL parameter along with
// the role the caller holds over it, or writes the failure response and
// returns false.
//
// The role comes from the same project-scoped lookup the read handlers use.
// That scoping is what contains a grant: a grant on /a matches /a and the
// paths beneath it in that project and nothing else, so naming a sibling
// folder's id gets a caller nowhere.
func (h *SharedHandler) sharedFolder(w http.ResponseWriter, r *http.Request, user *model.User) (*model.Folder, model.Role, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid folder ID")
		return nil, "", false
	}

	folder, err := h.folderRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get folder")
		return nil, "", false
	}
	if folder == nil {
		NotFound(w, "folder not found")
		return nil, "", false
	}

	role, ok, err := h.shareRepo.GetMaxRoleForFolderPath(r.Context(), user.ID, folder.ProjectID, folder.Path)
	if err != nil {
		InternalError(w, "failed to check share access")
		return nil, "", false
	}
	if !ok {
		Forbidden(w, "access denied")
		return nil, "", false
	}

	return folder, role, true
}

// sharedFile resolves the file named by the {id} URL parameter, its folder and
// the role the caller holds over it, or writes the failure response and
// returns false.
func (h *SharedHandler) sharedFile(w http.ResponseWriter, r *http.Request, user *model.User) (*model.File, *model.Folder, model.Role, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return nil, nil, "", false
	}

	file, err := h.fileRepo.GetByID(r.Context(), id)
	if err != nil {
		InternalError(w, "failed to get file")
		return nil, nil, "", false
	}
	if file == nil {
		NotFound(w, "file not found")
		return nil, nil, "", false
	}

	folder, err := h.folderRepo.GetByID(r.Context(), file.FolderID)
	if err != nil || folder == nil {
		NotFound(w, "file not found")
		return nil, nil, "", false
	}

	role, ok, err := h.getFileShareRole(r.Context(), user.ID, file, folder)
	if err != nil {
		InternalError(w, "failed to check share access")
		return nil, nil, "", false
	}
	if !ok {
		Forbidden(w, "access denied")
		return nil, nil, "", false
	}

	return file, folder, role, true
}

// getFileShareRole confirms that a file or one of its parent folders has a
// grant. The returned slug is compatibility metadata only; authorization
// unions all matching normalized roles in the evaluator.
func (h *SharedHandler) getFileShareRole(ctx context.Context, userID uuid.UUID, file *model.File, folder *model.Folder) (model.Role, bool, error) {
	role, ok, err := h.shareRepo.GetMaxRoleForFile(ctx, userID, folder.ProjectID, file.ID)
	if err != nil {
		return "", false, err
	}

	folderRole, folderOk, err := h.shareRepo.GetMaxRoleForFolderPath(ctx, userID, folder.ProjectID, folder.Path)
	if err != nil {
		return "", false, err
	}

	if folderOk {
		return folderRole, true, nil
	}

	return role, ok, nil
}

// authorize is the authoritative permission check for a shared resource.
// The legacy role returned by sharedFile/sharedFolder remains only for
// response and audit compatibility; it never decides whether a write is
// allowed.
func (h *SharedHandler) authorize(w http.ResponseWriter, r *http.Request, user *model.User, action authorization.Action, resource authorization.Resource) bool {
	decision, err := h.authorizer.Authorize(r.Context(), middleware.PrincipalFromUser(user), action, resource)
	if err != nil {
		InternalError(w, "authorization unavailable")
		return false
	}
	if !decision.Allow {
		Forbidden(w, "access denied")
		return false
	}
	return true
}
