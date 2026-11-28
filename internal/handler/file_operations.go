package handler

import (
	"errors"
	"net/http"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func requestActor(r *http.Request, access files.Access) files.Actor {
	ctx := r.Context()
	return files.Actor{
		Principal: authorization.PrincipalFromUser(middleware.GetUserFromContext(ctx)),
		Facts:     middleware.RequestFacts(ctx),
		Access:    access,
	}
}

func davActor(r *http.Request) files.Actor {
	actor := requestActor(r, files.ResourceAccess)
	actor.Via = "webdav"
	return actor
}

type operationError struct {
	status  int
	message string
}

type jsonOperationErrors struct {
	fallback       string
	messages       map[error]operationError
	conflict       string
	uploadConflict bool
}

// isDuplicateError reports whether the name collided with an existing entry.
func isDuplicateError(err error) bool {
	return errors.Is(err, repository.ErrUploadNameConflict) || repository.IsUniqueViolation(err)
}

var fileUpdateErrors = jsonOperationErrors{
	fallback: "failed to update file",
	messages: map[error]operationError{
		files.ErrInvalidName:             {http.StatusBadRequest, "invalid file name"},
		repository.ErrEntryNotFound:      {http.StatusNotFound, "file not found"},
		repository.ErrInvalidEntryParent: {http.StatusBadRequest, "invalid destination folder"},
	},
	conflict: "file with this name already exists in the destination folder",
}

var sharedFileUpdateErrors = jsonOperationErrors{
	fallback: fileUpdateErrors.fallback,
	messages: fileUpdateErrors.messages,
	conflict: "file with this name already exists",
}

var folderCreateErrors = jsonOperationErrors{
	fallback: "failed to create folder",
	messages: map[error]operationError{
		files.ErrMissingName:             {http.StatusBadRequest, "name is required"},
		files.ErrInvalidName:             {http.StatusBadRequest, "invalid folder name"},
		files.ErrInvalidTTL:              {http.StatusBadRequest, files.ErrInvalidTTL.Error()},
		repository.ErrInvalidEntryParent: {http.StatusBadRequest, "invalid parent folder"},
	},
	conflict: "folder with this name already exists",
}

var folderUpdateErrors = jsonOperationErrors{
	fallback: "failed to update folder",
	messages: map[error]operationError{
		files.ErrInvalidName:             {http.StatusBadRequest, "invalid folder name"},
		files.ErrInvalidTTL:              {http.StatusBadRequest, files.ErrInvalidTTL.Error()},
		repository.ErrEntryNotFound:      {http.StatusNotFound, "folder not found"},
		repository.ErrInvalidEntryParent: {http.StatusBadRequest, "invalid parent folder"},
		repository.ErrFolderMoveCycle:    {http.StatusBadRequest, repository.ErrFolderMoveCycle.Error()},
		repository.ErrModifyRoot:         {http.StatusBadRequest, "cannot modify root folder"},
	},
	conflict: "folder with this name already exists",
}

var sharedFolderUpdateErrors = jsonOperationErrors{
	fallback: folderUpdateErrors.fallback,
	messages: map[error]operationError{
		files.ErrInvalidName:        {http.StatusBadRequest, "invalid folder name"},
		repository.ErrEntryNotFound: {http.StatusNotFound, "folder not found"},
		repository.ErrModifyRoot:    {http.StatusForbidden, "the project root cannot be renamed"},
	},
	conflict: folderUpdateErrors.conflict,
}

var fileDeleteErrors = jsonOperationErrors{
	fallback: "failed to delete file",
	messages: map[error]operationError{
		repository.ErrTrashEntryNotFound: {http.StatusNotFound, "file not found"},
	},
}

var folderDeleteErrors = jsonOperationErrors{
	fallback: "failed to delete folder",
	messages: map[error]operationError{
		repository.ErrTrashEntryNotFound:   {http.StatusNotFound, "folder not found"},
		repository.ErrCannotTrashRoot:      {http.StatusForbidden, "the project root cannot be deleted"},
		authorization.ErrFolderIsGrantRoot: {http.StatusForbidden, "a folder shared with you cannot be deleted; ask its owner"},
	},
}

var restoreErrors = jsonOperationErrors{
	fallback: "failed to restore",
	messages: map[error]operationError{
		repository.ErrTrashEntryNotFound: {http.StatusNotFound, "trash entry not found"},
		repository.ErrQuotaExceeded:      {http.StatusInsufficientStorage, "restoring this would exceed the project's storage quota; free space first"},
	},
}

func writeJSONFileError(w http.ResponseWriter, err error, responses jsonOperationErrors) {
	if errors.Is(err, repository.ErrRevisionConflict) {
		writeRevisionConflict(w)
		return
	}
	if responses.uploadConflict && isDuplicateError(err) {
		UploadNameConflict(w, model.UploadConflictError)
		return
	}
	if authorization.IsDenied(err) {
		Forbidden(w, "access denied")
		return
	}
	var fileType *files.FileTypeError
	if errors.As(err, &fileType) {
		FileTypeNotAllowed(w, fileType.Name, fileType.Policy)
		return
	}
	for cause, reply := range responses.messages {
		if errors.Is(err, cause) {
			Error(w, reply.status, reply.message)
			return
		}
	}
	if responses.conflict != "" && isDuplicateError(err) {
		Conflict(w, responses.conflict)
		return
	}
	InternalError(w, responses.fallback)
}

var sharedUploadErrors = jsonOperationErrors{
	fallback: "failed to upload file",
	messages: map[error]operationError{
		files.ErrInvalidName:           {http.StatusBadRequest, "invalid filename"},
		files.ErrFileTooLarge:          {http.StatusRequestEntityTooLarge, "file too large"},
		repository.ErrQuotaExceeded:    {http.StatusInsufficientStorage, "storage quota exceeded"},
		repository.ErrUploadFolderGone: {http.StatusNotFound, "folder not found"},
	},
	conflict: "a file with that name already exists",
}

var publicUploadErrors = jsonOperationErrors{
	uploadConflict: true,
	fallback:       "failed to upload file",
	messages: map[error]operationError{
		files.ErrInvalidName:             {http.StatusBadRequest, "invalid filename"},
		files.ErrFileTooLarge:            {http.StatusRequestEntityTooLarge, "file too large"},
		repository.ErrQuotaExceeded:      {http.StatusInsufficientStorage, "storage quota exceeded"},
		files.ErrShareLinkNoLongerUsable: {http.StatusNotFound, "share link not found"},
		repository.ErrUploadFolderGone:   {http.StatusNotFound, "share link not found"},
	},
}

var revisionRestoreErrors = jsonOperationErrors{
	fallback: "failed to restore version",
	messages: map[error]operationError{
		repository.ErrQuotaExceeded: {http.StatusInsufficientStorage, "storage quota exceeded"},
		repository.ErrEntryNotFound: {http.StatusNotFound, "file not found"},
	},
}

var davFileErrors = map[error]operationError{
	files.ErrInvalidName:               {http.StatusBadRequest, "invalid name"},
	files.ErrFileTooLarge:              {http.StatusRequestEntityTooLarge, "file too large"},
	files.ErrSameEntry:                 {http.StatusForbidden, "source and destination are the same entry"},
	files.ErrDestinationExists:         {http.StatusPreconditionFailed, "destination already exists"},
	repository.ErrFileNameNotAllowed:   {http.StatusUnsupportedMediaType, "file type not allowed"},
	repository.ErrQuotaExceeded:        {http.StatusInsufficientStorage, "storage quota exceeded"},
	repository.ErrInvalidEntryParent:   {http.StatusConflict, "destination parent does not exist"},
	repository.ErrUploadFolderGone:     {http.StatusConflict, "destination parent does not exist"},
	repository.ErrFolderMoveCycle:      {http.StatusConflict, repository.ErrFolderMoveCycle.Error()},
	repository.ErrMovePathChanged:      {http.StatusPreconditionFailed, repository.ErrMovePathChanged.Error()},
	repository.ErrRevisionConflict:     {http.StatusPreconditionFailed, repository.ErrRevisionConflict.Error()},
	repository.ErrEntryNotFound:        {http.StatusNotFound, "source not found"},
	repository.ErrTrashEntryNotFound:   {http.StatusNotFound, "not found"},
	repository.ErrModifyRoot:           {http.StatusForbidden, repository.ErrModifyRoot.Error()},
	repository.ErrCannotTrashRoot:      {http.StatusForbidden, "cannot delete the project root"},
	authorization.ErrFolderIsGrantRoot: {http.StatusForbidden, "a folder shared with you cannot be deleted"},
}

func (h *WebDAVHandler) writeDAVFileError(w http.ResponseWriter, r *http.Request, err error, overwrite bool) {
	if authorization.IsDenied(err) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	for cause, reply := range davFileErrors {
		if errors.Is(err, cause) {
			http.Error(w, reply.message, reply.status)
			return
		}
	}
	if isDuplicateError(err) {
		status := http.StatusConflict
		switch {
		case r.Method == "MKCOL":
			status = http.StatusMethodNotAllowed
		case r.Method == "MOVE" && !overwrite:
			status = http.StatusPreconditionFailed
		}
		http.Error(w, "destination already exists", status)
		return
	}
	h.internalError(w, "file operation failed", err)
}

var downloadErrors = jsonOperationErrors{fallback: "failed to get file"}

func writeRevisionConflict(w http.ResponseWriter) {
	w.Header().Set("Upload-Conflict", "revision_conflict")
	JSON(w, http.StatusConflict, httpx.Failure{Error: repository.ErrRevisionConflict.Error(), Code: "revision_conflict"})
}
