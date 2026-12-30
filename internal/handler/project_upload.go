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
	part, header, ok := multipartFile(w, r, h.operations.ProjectUploadLimit(ctx, project.ID),
		"folder_id", "folder_path", "create_parents", "conflict_policy", "expected_revision_id", "ttl_days", "clear_ttl")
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

	var expected uuid.UUID
	if raw := r.PostFormValue("expected_revision_id"); raw != "" {
		if expected, err = uuid.Parse(raw); err != nil {
			BadRequest(w, "invalid expected_revision_id")
			return
		}
		if policy != model.UploadConflictReplace {
			conflictingParameters(w, "expected_revision_id needs conflict_policy=replace")
			return
		}
	}
	clearTTL, ok := formBool(w, r, "clear_ttl")
	if !ok {
		return
	}
	if clearTTL && r.PostFormValue("ttl_days") != "" {
		conflictingParameters(w, "send ttl_days or clear_ttl, not both")
		return
	}
	ttl, err := h.operations.ParseUploadTTL(project, r.PostFormValue("ttl_days"), clearTTL)
	if err != nil {
		writeJSONUploadError(w, err, "invalid file lifetime")
		return
	}
	upload := files.Upload{
		Name: name, Size: header.Size, TTLDays: ttl, MimeType: header.Header.Get("Content-Type"), Body: part,
		ConflictPolicy: policy, ExpectedRevisionID: expected,
	}
	if !h.setUploadFolder(w, r, actor, project, &upload) {
		return
	}

	record, stored, err := h.operations.Upload(ctx, actor, project, upload)
	countUpload(r, "multipart", record, err)
	if err != nil {
		writeJSONUploadError(w, err, "failed to upload file")
		return
	}
	if !stored {
		Success(w, h.withPath(ctx, project, record))
		return
	}
	Created(w, h.withPath(ctx, project, record))
}

// setUploadFolder leaves FolderPath empty for a folder named by ID, which may
// move while the file is sent.
func (h *FileHandler) setUploadFolder(w http.ResponseWriter, r *http.Request, actor files.Actor, project *model.Project, upload *files.Upload) bool {
	rawID := r.PostFormValue("folder_id")
	rawPath, byPath := r.PostForm["folder_path"]
	createParents, ok := formBool(w, r, "create_parents")
	if !ok {
		return false
	}
	switch {
	case byPath && rawID != "":
		conflictingParameters(w, "send folder_id or folder_path, not both")
		return false
	case createParents && !byPath:
		conflictingParameters(w, "create_parents needs folder_path")
		return false
	}

	var folder *model.Folder
	var err error
	switch {
	case byPath:
		folder, upload.NewFolders, err = h.operations.Destination(r.Context(), actor, project, rawPath[0], createParents)
	case rawID == "":
		folder, err = h.tree.GetRootFolder(r.Context(), project.ID, actor.Principal.ID)
	default:
		folderID, parseErr := uuid.Parse(rawID)
		if parseErr != nil {
			BadRequest(w, "invalid folder_id")
			return false
		}
		folder, err = h.tree.GetProjectFolder(r.Context(), folderID, project.ID)
	}
	if err != nil {
		writeJSONFileError(w, err, "failed to get upload folder")
		return false
	}
	if folder == nil {
		NotFound(w, "folder")
		return false
	}
	upload.FolderID = folder.ID
	if byPath {
		upload.FolderPath = folder.Path
	}
	return true
}

func formBool(w http.ResponseWriter, r *http.Request, name string) (value, ok bool) {
	return strictBool(w, name, r.PostFormValue(name))
}

func metadataBool(w http.ResponseWriter, metadata map[string]string, name string) (value, ok bool) {
	return strictBool(w, name, metadata[name])
}

func strictBool(w http.ResponseWriter, name, raw string) (value, ok bool) {
	switch raw {
	case "", "false":
		return false, true
	case "true":
		return true, true
	}
	BadRequest(w, name+" must be true or false")
	return false, false
}
