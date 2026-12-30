package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

func requestActor(r *http.Request, access files.Access) files.Actor {
	ctx := r.Context()
	return files.Actor{
		Principal: authorization.PrincipalFromUser(middleware.User(ctx)),
		Facts:     middleware.RequestFacts(ctx),
		Access:    access,
	}
}

func linkActor(r *http.Request, link *model.ShareLink) files.Actor {
	return files.Actor{Access: files.LinkAccess, Link: link, Facts: middleware.RequestFacts(r.Context())}
}

func davActor(r *http.Request) files.Actor {
	actor := requestActor(r, files.ResourceAccess)
	actor.Via = "webdav"
	return actor
}

// queryPath is required, so that a request without it never means the root.
func queryPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	paths := r.URL.Query()["path"]
	if len(paths) != 1 {
		BadRequest(w, "send one path, such as ?path=Reports/2026")
		return "", false
	}
	return paths[0], true
}

func findResource(r *http.Request, operations *files.Operations, project *model.Project, rawPath string) (model.ResourceType, uuid.UUID, error) {
	file, folder, err := operations.FindEntry(r.Context(), requestActor(r, files.ProjectAccess), project, rawPath)
	switch {
	case err != nil:
		return "", uuid.Nil, err
	case folder != nil:
		return model.ResourceTypeFolder, folder.ID, nil
	default:
		return model.ResourceTypeFile, file.ID, nil
	}
}

// resourceAtPath is findResource for a request that can name the resource by
// type and ID instead.
func resourceAtPath(w http.ResponseWriter, r *http.Request, operations *files.Operations, project *model.Project, rawPath string, alsoByID bool) (model.ResourceType, uuid.UUID, bool) {
	if alsoByID {
		conflictingParameters(w, "send resource_path, or resource_type and resource_id, not both")
		return "", uuid.Nil, false
	}
	kind, id, err := findResource(r, operations, project, rawPath)
	if err != nil {
		writeJSONFileError(w, err, "failed to get resource")
		return "", uuid.Nil, false
	}
	return kind, id, true
}

type operationError struct {
	status  int
	code    string
	message string
}

var (
	fileTypeFailure     = operationError{http.StatusUnsupportedMediaType, "file_type_not_allowed", "This file type is not allowed."}
	filenameConflict    = operationError{http.StatusConflict, "filename_conflict", "A file or folder with that name already exists"}
	fileOperationErrors = []struct {
		cause error
		reply operationError
	}{
		{files.ErrNoChanges, operationError{http.StatusBadRequest, "no_changes", files.ErrNoChanges.Error()}},
		{files.ErrMissingName, operationError{http.StatusBadRequest, "missing_name", files.ErrMissingName.Error()}},
		{files.ErrInvalidName, operationError{http.StatusBadRequest, "invalid_name", files.ErrInvalidName.Error()}},
		{files.ErrInvalidPath, operationError{http.StatusBadRequest, "invalid_path", files.ErrInvalidPath.Error()}},
		{files.ErrTooManyNewFolders, operationError{http.StatusBadRequest, "invalid_path", files.ErrTooManyNewFolders.Error()}},
		{files.ErrInvalidTTL, operationError{http.StatusBadRequest, "invalid_ttl", files.ErrInvalidTTL.Error()}},
		{files.ErrInvalidFileTTL, operationError{http.StatusBadRequest, "invalid_ttl", files.ErrInvalidFileTTL.Error()}},
		{files.ErrConflictingFileExpiry, operationError{http.StatusBadRequest, "conflicting_parameters", files.ErrConflictingFileExpiry.Error()}},
		{service.ErrFileTTLRange, operationError{http.StatusBadRequest, "invalid_ttl", service.ErrFileTTLRange.Error()}},
		{listing.ErrFolderTooLarge, operationError{http.StatusBadRequest, "list_too_large", listing.ErrFolderTooLarge.Error()}},
		{files.ErrFileTooLarge, operationError{http.StatusRequestEntityTooLarge, "too_large", files.ErrFileTooLarge.Error()}},
		{files.ErrZIPEntries, operationError{http.StatusUnprocessableEntity, "zip_too_large", files.ErrZIPEntries.Error()}},
		{files.ErrZIPBytes, operationError{http.StatusUnprocessableEntity, "zip_too_large", files.ErrZIPBytes.Error()}},
		{errZIPPreparationTimeout, operationError{http.StatusUnprocessableEntity, "zip_timeout", errZIPPreparationTimeout.Error()}},
		{errZIPDownloads, operationError{http.StatusTooManyRequests, "rate_limited", errZIPDownloads.Error()}},
		{files.ErrShareLinkNoLongerUsable, operationError{http.StatusNotFound, "share_link_not_found", "share link not found"}},
		{files.ErrReplacementForbidden, operationError{http.StatusForbidden, "replacement_forbidden", files.ErrReplacementForbidden.Error()}},
		{files.ErrOutsideLink, operationError{http.StatusForbidden, "outside_share_link", files.ErrOutsideLink.Error()}},
		{files.ErrSameEntry, operationError{http.StatusForbidden, "same_entry", files.ErrSameEntry.Error()}},
		{files.ErrDestinationExists, operationError{http.StatusPreconditionFailed, "destination_exists", files.ErrDestinationExists.Error()}},
		{repository.ErrEntryNotFound, operationError{http.StatusNotFound, "entry_not_found", repository.ErrEntryNotFound.Error()}},
		{repository.ErrTrashEntryNotFound, operationError{http.StatusNotFound, "trash_entry_not_found", repository.ErrTrashEntryNotFound.Error()}},
		{repository.ErrShareLinkNotFound, operationError{http.StatusNotFound, "share_link_not_found", repository.ErrShareLinkNotFound.Error()}},
		{repository.ErrInvalidEntryParent, operationError{http.StatusNotFound, "folder_not_found", "folder not found"}},
		{repository.ErrFolderMoveCycle, operationError{http.StatusConflict, "folder_move_cycle", repository.ErrFolderMoveCycle.Error()}},
		{repository.ErrModifyRoot, operationError{http.StatusForbidden, "root_folder", repository.ErrModifyRoot.Error()}},
		{repository.ErrMovePathChanged, operationError{http.StatusPreconditionFailed, "path_changed", repository.ErrMovePathChanged.Error()}},
		// ErrFolderMoved wraps ErrRevisionConflict, so it must come first.
		{files.ErrFolderMoved, operationError{http.StatusConflict, "folder_moved", "The folder moved while the request ran. Send it again."}},
		{repository.ErrRevisionConflict, operationError{http.StatusConflict, "revision_conflict", repository.ErrRevisionConflict.Error()}},
		{repository.ErrUploadSkipped, operationError{http.StatusConflict, "upload_skipped", filenameConflict.message}},
		{repository.ErrOffsetConflict, operationError{http.StatusConflict, "upload_offset_conflict", "upload lease changed; check the offset before resuming"}},
		{repository.ErrUploadFolderGone, operationError{http.StatusConflict, "folder_gone", "the destination folder no longer exists"}},
		{repository.ErrUserQuotaExceeded, operationError{http.StatusInsufficientStorage, "user_quota_exceeded", repository.ErrUserQuotaExceeded.Error()}},
		{repository.ErrQuotaExceeded, operationError{http.StatusInsufficientStorage, "project_quota_exceeded", repository.ErrQuotaExceeded.Error()}},
		{repository.ErrFileNameNotAllowed, fileTypeFailure},
		{authorization.ErrFolderIsGrantRoot, operationError{http.StatusForbidden, "grant_root", "a folder shared with you cannot be deleted; ask its owner"}},
	}
)

func isDuplicateError(err error) bool {
	return errors.Is(err, repository.ErrUploadNameConflict) || repository.IsUniqueViolation(err)
}

func classifyFileError(err error) operationError {
	if authorization.IsDenied(err) {
		return operationError{http.StatusForbidden, "forbidden", "access denied"}
	}
	if capErr, ok := errors.AsType[*service.FileTTLCapError](err); ok {
		return operationError{http.StatusBadRequest, "ttl_too_long", capErr.Error()}
	}
	if uploadErr, ok := errors.AsType[*files.UploadSessionError](err); ok && uploadErr.Issue == files.UploadInvalid {
		return operationError{http.StatusBadRequest, "invalid_request", uploadErr.Message}
	}
	if pathErr, ok := errors.AsType[*files.PathError](err); ok {
		switch {
		case errors.Is(err, files.ErrNotAFolder):
			return operationError{http.StatusConflict, "not_a_folder", pathErr.Path + " is a file, not a folder"}
		case errors.Is(err, files.ErrNotAFile):
			return operationError{http.StatusConflict, "not_a_file", pathErr.Path + " is a folder, not a file"}
		case errors.Is(err, files.ErrFileNotFound):
			return operationError{http.StatusNotFound, "file_not_found", "file not found: " + pathErr.Path}
		case errors.Is(err, repository.ErrEntryNotFound):
			return operationError{http.StatusNotFound, "entry_not_found", "file or folder not found: " + pathErr.Path}
		}
		message := "folder not found: " + pathErr.Path
		if pathErr.CanCreate {
			message += " (send create_parents=true to create it)"
		}
		return operationError{http.StatusNotFound, "folder_not_found", message}
	}
	for _, spec := range fileOperationErrors {
		if errors.Is(err, spec.cause) {
			return spec.reply
		}
	}
	if isDuplicateError(err) {
		return filenameConflict
	}
	return operationError{}
}

func writeJSONFileError(w http.ResponseWriter, err error, fallback string) {
	writeJSONOperationError(w, err, fallback, false)
}

func writeJSONUploadError(w http.ResponseWriter, err error, fallback string) {
	writeJSONOperationError(w, err, fallback, true)
}

func writeJSONOperationError(w http.ResponseWriter, err error, fallback string, upload bool) {
	reply := classifyFileError(err)
	if reply.status == 0 {
		InternalError(w, fallback)
		return
	}
	writeOperationFailure(w, err, reply, upload)
}

func writeOperationFailure(w http.ResponseWriter, err error, reply operationError, upload bool) {
	if fileType, ok := errors.AsType[*files.FileTypeError](err); ok {
		FileTypeNotAllowed(w, fileType.Name, fileType.Policy)
		return
	}
	if reply.code == "revision_conflict" || (upload && (reply.code == "filename_conflict" || reply.code == "upload_skipped")) {
		w.Header().Set("Upload-Conflict", reply.code)
	}
	var data any
	if pathErr, ok := errors.AsType[*files.PathError](err); ok {
		data = map[string]string{"path": pathErr.Path}
	}
	httpx.Fail(w, reply.status, reply.code, reply.message, data)
}

func (h *WebDAVHandler) writeDAVFileError(w http.ResponseWriter, r *http.Request, err error) {
	reply := classifyFileError(err)
	if reply.status == 0 {
		h.internalError(w, "file operation failed", err)
		return
	}
	switch {
	case errors.Is(err, repository.ErrInvalidEntryParent):
		// DAV requires a conflict when an intermediate collection is absent.
		reply.status = http.StatusConflict
	case errors.Is(err, repository.ErrRevisionConflict):
		reply.status = http.StatusPreconditionFailed
	case reply.code == filenameConflict.code:
		switch {
		case r.Method == http.MethodPut && strings.TrimSpace(r.Header.Get("If-None-Match")) == "*":
			reply.status = http.StatusPreconditionFailed
		case r.Method == "MKCOL":
			reply.status = http.StatusMethodNotAllowed
		case (r.Method == "MOVE" || r.Method == "COPY") && strings.EqualFold(r.Header.Get("Overwrite"), "F"):
			reply.status = http.StatusPreconditionFailed
		}
		reply.message = "destination already exists"
	}
	http.Error(w, reply.message, reply.status)
}

func writeTUSPublicationError(w http.ResponseWriter, err error) bool {
	reply := classifyFileError(err)
	if reply.status == 0 {
		return false
	}
	if errors.Is(err, repository.ErrOffsetConflict) || errors.Is(err, repository.ErrUploadFolderGone) {
		http.Error(w, reply.message, reply.status)
	} else {
		writeOperationFailure(w, err, reply, true)
	}
	return true
}
