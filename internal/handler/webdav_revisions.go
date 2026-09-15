package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// replaceDAVFile publishes a copy of source as destination's next version for
// COPY and MOVE over an existing file.
func (h *WebDAVHandler) replaceDAVFile(w http.ResponseWriter, r *http.Request, project *model.Project, user *model.User, source, destination *model.File) {
	if source.ID == destination.ID {
		http.Error(w, "source and destination are the same file", http.StatusForbidden)
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileUpload, authorization.FileResource(project.ID, destination.ID)) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	key := revisionStorageKey(project)
	if err := h.deletions.Enqueue(ctx, project.StorageBackend, []string{key}); err != nil {
		h.internalError(w, "failed to register replacement", err)
		return
	}
	if err := h.storageManager.GetBackendForProject(project).Copy(ctx, source.StorageKey, key); err != nil {
		h.internalError(w, "failed to copy replacement", err)
		return
	}
	versionLimit := h.settings.Get().FileVersionLimit

	// Re-checked inside the replacement transaction, against the destination as
	// it stands there. The object copy above can run for minutes, which is more
	// than enough for the destination to be moved out of the caller's reach,
	// and replacing a file needs the same authority as removing it.
	// Both permissions, because overwriting is both: it destroys the
	// destination's current content and publishes new content over it. Callers
	// establish the same pair before getting here — COPY and MOVE authorize
	// file.delete on the destination in their overwrite branch, and this
	// function authorizes file.upload above — but those answers were given
	// before the object copy, which can run for minutes. Re-checking only one
	// of them would leave the other stale.
	principal := middleware.PrincipalFromUser(user)
	target := authorization.AllFileMutationChecks(
		h.authorizer.FileMutationCheck(principal, authorization.ActionFileUpload),
		h.authorizer.FileMutationCheck(principal, authorization.ActionFileDelete),
	)

	var err error
	if r.Method == "MOVE" {
		if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, source.ID)) {
			return
		}
		err = h.projectRepo.ReplaceFileByMoveChecked(ctx, project.ID, destination, source, key, user.ID, versionLimit, target,
			h.authorizer.FileMutationCheck(principal, authorization.ActionFileDelete))
	} else {
		next := &model.File{StorageKey: key, SizeBytes: source.SizeBytes, MimeType: source.MimeType, ChecksumSHA256: source.ChecksumSHA256, UploadedBy: user.ID}
		err = h.projectRepo.ReplaceFileContentWithinQuotaChecked(ctx, project.ID, destination.ID, next, destination.RevisionID, versionLimit, target)
	}
	h.finishDAVReplacement(w, r, project, user, destination.ID, err, model.JSONB{"source_file_id": source.ID, "method": r.Method})
}

// finishDAVReplacement maps the repository outcome of an overwrite to WebDAV
// status codes, reloads the file for its ETag, and audits the overwrite.
func (h *WebDAVHandler) finishDAVReplacement(w http.ResponseWriter, r *http.Request, project *model.Project, user *model.User, fileID uuid.UUID, err error, metadata model.JSONB) {
	fail := func(status int, message string) {
		http.Error(w, message, status)
		metrics.WebDAVRequestsTotal.WithLabelValues(r.Method, strconv.Itoa(status)).Inc()
	}
	var denied *authorization.DeniedError
	switch {
	case errors.As(err, &denied):
		fail(http.StatusForbidden, "access denied")
		return
	case errors.Is(err, repository.ErrRevisionConflict):
		fail(http.StatusPreconditionFailed, err.Error())
		return
	case errors.Is(err, repository.ErrQuotaExceeded):
		fail(http.StatusInsufficientStorage, "storage quota exceeded")
		return
	case err != nil:
		fail(http.StatusInternalServerError, "failed to publish replacement")
		return
	}
	current, err := h.fileRepo.GetByIDForProject(r.Context(), fileID, project.ID)
	if err != nil || current == nil {
		fail(http.StatusInternalServerError, "failed to reload replacement")
		return
	}
	metadata["revision_id"] = current.RevisionID
	h.auditService.LogWithRequest(r, &service.AuditEntry{UserID: &user.ID, Action: "webdav.file.overwrite", ResourceType: "file", ResourceID: fileID, ProjectID: project.ID, Metadata: metadata})
	w.Header().Set("ETag", fileETag(current))
	w.WriteHeader(http.StatusNoContent)
	metrics.WebDAVRequestsTotal.WithLabelValues(r.Method, "204").Inc()
}

// cleanupRefresher pushes the queued deletion of key out again while a long
// body streams in, so a write slower than the object grace period is not
// reaped between its last byte and its publication.
type cleanupRefresher struct {
	io.Reader
	ctx       context.Context
	deletions *repository.ObjectDeletionRepository
	key       string
	refreshed time.Time
}

func (c *cleanupRefresher) Read(p []byte) (int, error) {
	if time.Since(c.refreshed) > repository.ObjectDeletionGrace/4 {
		if err := c.deletions.Extend(c.ctx, c.key); err != nil {
			return 0, err
		}
		c.refreshed = time.Now()
	}
	return c.Reader.Read(p)
}
