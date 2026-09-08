package handler

import (
	"context"
	"errors"
	"net/http"
	"path"
	"time"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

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
	key := path.Join(project.ID.String(), "revisions", repository.NewUUID().String())
	if err := h.fileRepo.PrepareRevisionObject(ctx, key, project.StorageBackend); err != nil {
		h.internalError(w, "failed to register replacement", err)
		return
	}
	if err := h.storageManager.GetBackendForProject(project).Copy(ctx, source.StorageKey, key); err != nil {
		h.internalError(w, "failed to copy replacement", err)
		return
	}
	var err error
	if r.Method == "MOVE" {
		if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, source.ID)) {
			return
		}
		err = h.projectRepo.ReplaceFileByMove(ctx, project.ID, destination, source, key, user.ID)
	} else {
		err = h.projectRepo.ReplaceFileContentWithinQuota(ctx, project.ID, destination.ID, key, source.SizeBytes, source.MimeType, source.ChecksumSHA256, user.ID, destination.RevisionID)
	}
	if err != nil {
		if errors.Is(err, repository.ErrRevisionConflict) {
			http.Error(w, err.Error(), http.StatusPreconditionFailed)
			return
		}
		if errors.Is(err, repository.ErrQuotaExceeded) {
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
			return
		}
		h.internalError(w, "failed to publish replacement", err)
		return
	}
	current, err := h.fileRepo.GetByIDForProject(ctx, destination.ID, project.ID)
	if err != nil || current == nil {
		h.internalError(w, "failed to reload replacement", err)
		return
	}
	h.auditService.LogWithRequest(r, &service.AuditEntry{UserID: &user.ID, Action: "webdav.file.overwrite", ResourceType: "file", ResourceID: destination.ID, ProjectID: project.ID, Metadata: model.JSONB{"revision_id": current.RevisionID, "source_file_id": source.ID, "method": r.Method}})
	w.Header().Set("ETag", fileETag(current))
	w.WriteHeader(http.StatusNoContent)
}
