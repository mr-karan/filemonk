package handler

import (
	"errors"
	"net/http"
	"strings"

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
		{files.ErrNoChanges, operationError{http.StatusBadRequest, "", files.ErrNoChanges.Error()}},
		{files.ErrMissingName, operationError{http.StatusBadRequest, "", files.ErrMissingName.Error()}},
		{files.ErrInvalidName, operationError{http.StatusBadRequest, "", files.ErrInvalidName.Error()}},
		{files.ErrInvalidTTL, operationError{http.StatusBadRequest, "", files.ErrInvalidTTL.Error()}},
		{files.ErrInvalidFileTTL, operationError{http.StatusBadRequest, "", files.ErrInvalidFileTTL.Error()}},
		{files.ErrConflictingFileExpiry, operationError{http.StatusBadRequest, "", files.ErrConflictingFileExpiry.Error()}},
		{service.ErrFileTTLRange, operationError{http.StatusBadRequest, "", service.ErrFileTTLRange.Error()}},
		{listing.ErrFolderTooLarge, operationError{http.StatusBadRequest, "", listing.ErrFolderTooLarge.Error()}},
		{files.ErrFileTooLarge, operationError{http.StatusRequestEntityTooLarge, "", files.ErrFileTooLarge.Error()}},
		{files.ErrZIPEntries, operationError{http.StatusUnprocessableEntity, "", files.ErrZIPEntries.Error()}},
		{files.ErrZIPBytes, operationError{http.StatusUnprocessableEntity, "", files.ErrZIPBytes.Error()}},
		{errZIPPreparationTimeout, operationError{http.StatusUnprocessableEntity, "", errZIPPreparationTimeout.Error()}},
		{errZIPDownloads, operationError{http.StatusTooManyRequests, "", errZIPDownloads.Error()}},
		{files.ErrShareLinkNoLongerUsable, operationError{http.StatusNotFound, "", "share link not found"}},
		{files.ErrReplacementForbidden, operationError{http.StatusForbidden, "", files.ErrReplacementForbidden.Error()}},
		{files.ErrOutsideLink, operationError{http.StatusForbidden, "", files.ErrOutsideLink.Error()}},
		{files.ErrSameEntry, operationError{http.StatusForbidden, "", files.ErrSameEntry.Error()}},
		{files.ErrDestinationExists, operationError{http.StatusPreconditionFailed, "", files.ErrDestinationExists.Error()}},
		{repository.ErrEntryNotFound, operationError{http.StatusNotFound, "", repository.ErrEntryNotFound.Error()}},
		{repository.ErrTrashEntryNotFound, operationError{http.StatusNotFound, "", repository.ErrTrashEntryNotFound.Error()}},
		{repository.ErrShareLinkNotFound, operationError{http.StatusNotFound, "", repository.ErrShareLinkNotFound.Error()}},
		{repository.ErrInvalidEntryParent, operationError{http.StatusBadRequest, "", "destination folder not found"}},
		{repository.ErrFolderMoveCycle, operationError{http.StatusConflict, "", repository.ErrFolderMoveCycle.Error()}},
		{repository.ErrModifyRoot, operationError{http.StatusForbidden, "", repository.ErrModifyRoot.Error()}},
		{repository.ErrMovePathChanged, operationError{http.StatusPreconditionFailed, "", repository.ErrMovePathChanged.Error()}},
		{repository.ErrRevisionConflict, operationError{http.StatusConflict, "revision_conflict", repository.ErrRevisionConflict.Error()}},
		{repository.ErrUploadSkipped, operationError{http.StatusConflict, "upload_skipped", filenameConflict.message}},
		{repository.ErrOffsetConflict, operationError{http.StatusConflict, "", "upload lease changed; check the offset before resuming"}},
		{repository.ErrUploadFolderGone, operationError{http.StatusConflict, "", "the destination folder no longer exists"}},
		{repository.ErrUserQuotaExceeded, operationError{http.StatusInsufficientStorage, "", repository.ErrUserQuotaExceeded.Error()}},
		{repository.ErrQuotaExceeded, operationError{http.StatusInsufficientStorage, "", repository.ErrQuotaExceeded.Error()}},
		{repository.ErrFileNameNotAllowed, fileTypeFailure},
		{authorization.ErrFolderIsGrantRoot, operationError{http.StatusForbidden, "", "a folder shared with you cannot be deleted; ask its owner"}},
	}
)

func isDuplicateError(err error) bool {
	return errors.Is(err, repository.ErrUploadNameConflict) || repository.IsUniqueViolation(err)
}

func classifyFileError(err error) operationError {
	if authorization.IsDenied(err) {
		return operationError{http.StatusForbidden, "", "access denied"}
	}
	if capErr, ok := errors.AsType[*service.FileTTLCapError](err); ok {
		return operationError{http.StatusBadRequest, "", capErr.Error()}
	}
	if uploadErr, ok := errors.AsType[*files.UploadSessionError](err); ok && uploadErr.Issue == files.UploadInvalid {
		return operationError{http.StatusBadRequest, "", uploadErr.Message}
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
	JSON(w, reply.status, httpx.Failure{Error: reply.message, Code: reply.code})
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
