package handler

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

func (h *FileHandler) UploadFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	project := middleware.Project(ctx)
	actor := requestActor(r, files.ProjectAccess)
	part, header, ok := multipartFile(w, r, h.operations.ProjectUploadLimit(ctx, project.ID))
	if !ok {
		return
	}
	defer func() { _ = part.Close() }()

	name, err := files.SanitizeUploadName(header.Filename)
	if err != nil {
		BadRequest(w, "invalid filename")
		return
	}

	policy := model.UploadConflictPolicy(r.PostFormValue("conflict_policy"))
	switch policy {
	case "", model.UploadConflictError, model.UploadConflictSkip, model.UploadConflictKeepBoth, model.UploadConflictReplace:
	default:
		BadRequest(w, "invalid conflict_policy")
		return
	}

	var folder *model.Folder
	rawFolder := r.PostFormValue("folder_id")
	if rawFolder == "" {
		folder, err = h.tree.GetRootFolder(ctx, project.ID, actor.Principal.ID)
	} else {
		folderID, parseErr := uuid.Parse(rawFolder)
		if parseErr != nil {
			BadRequest(w, "invalid folder_id")
			return
		}
		folder, err = h.tree.GetProjectFolder(ctx, folderID, project.ID)
	}
	if err != nil {
		InternalError(w, "failed to get upload folder")
		return
	}
	if folder == nil {
		NotFound(w, "folder not found")
		return
	}

	mimeType := header.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	ttl, err := h.operations.ParseUploadTTL(project, r.PostFormValue("ttl_days"), r.PostFormValue("clear_ttl") == "true")
	if err != nil {
		writeJSONUploadError(w, err, "invalid file lifetime")
		return
	}
	record, err := h.operations.Upload(ctx, actor, project, files.Upload{
		FolderID: folder.ID, Name: name, Size: header.Size, TTLDays: ttl, MimeType: mimeType, Body: part, ConflictPolicy: policy,
	})
	if err != nil {
		writeJSONUploadError(w, err, "failed to upload file")
		return
	}
	Created(w, record)
}
