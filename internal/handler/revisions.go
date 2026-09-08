package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

func (h *FileHandler) Revisions(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return
	}
	rows, err := h.fileRepo.Revisions(r.Context(), project.ID, id)
	if err != nil {
		InternalError(w, "failed to list versions")
		return
	}
	if len(rows) == 0 {
		NotFound(w, "file not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	Success(w, rows)
}

func (h *FileHandler) revisionObject(w http.ResponseWriter, r *http.Request) (*model.Project, *model.File) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return nil, nil
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid file ID")
		return nil, nil
	}
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionID"))
	if err != nil {
		BadRequest(w, "invalid revision ID")
		return nil, nil
	}
	file, err := h.fileRepo.RevisionObject(r.Context(), project.ID, id, revisionID)
	if err != nil {
		InternalError(w, "failed to get version")
		return nil, nil
	}
	if file == nil {
		NotFound(w, "version not found")
		return nil, nil
	}
	return project, file
}

func (h *FileHandler) DownloadRevision(w http.ResponseWriter, r *http.Request) {
	project, file := h.revisionObject(w, r)
	if file == nil {
		return
	}
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	backend := h.storageManager.GetBackendForProject(project)
	h.auditService.LogWithRequest(r, &service.AuditEntry{UserID: &user.ID, Action: "file.revision.download", ResourceType: "file", ResourceID: file.ID, ProjectID: project.ID, Metadata: model.JSONB{"revision_id": file.RevisionID}})
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("preview") != "1" && storage.CanExpirePresignedURLs(backend) {
		url, err := backend.GetPresignedURL(r.Context(), file.StorageKey, file.Name, sharePresignTTL)
		if err != nil {
			InternalError(w, "failed to sign version download")
			return
		}
		http.Redirect(w, r, url, http.StatusTemporaryRedirect)
		return
	}
	reader, err := backend.Get(r.Context(), file.StorageKey)
	if err != nil {
		InternalError(w, "failed to read version")
		return
	}
	serveFileDownload(w, r, file, reader)
}

func (h *FileHandler) RestoreRevision(w http.ResponseWriter, r *http.Request) {
	project, file := h.revisionObject(w, r)
	if file == nil {
		return
	}
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		Unauthorized(w, "not authenticated")
		return
	}
	var input struct {
		ExpectedRevisionID uuid.UUID `json:"expected_revision_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input); err != nil || input.ExpectedRevisionID == uuid.Nil {
		BadRequest(w, "expected_revision_id is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	key := path.Join(project.ID.String(), "revisions", repository.NewUUID().String())
	if err := h.fileRepo.PrepareRevisionObject(ctx, key, project.StorageBackend); err != nil {
		InternalError(w, "failed to register restore")
		return
	}
	backend := h.storageManager.GetBackendForProject(project)
	if err := backend.Copy(ctx, file.StorageKey, key); err != nil {
		InternalError(w, "failed to copy version")
		return
	}
	if err := h.projectRepo.ReplaceFileContentWithinQuota(ctx, project.ID, file.ID, key, file.SizeBytes, file.MimeType, file.ChecksumSHA256, user.ID, input.ExpectedRevisionID); err != nil {
		if errors.Is(err, repository.ErrRevisionConflict) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if errors.Is(err, repository.ErrQuotaExceeded) {
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
			return
		}
		InternalError(w, "failed to restore version")
		return
	}
	current, err := h.fileRepo.GetByIDForProject(ctx, file.ID, project.ID)
	if err != nil || current == nil {
		InternalError(w, "failed to reload restored version")
		return
	}
	h.auditService.LogWithRequest(r, &service.AuditEntry{UserID: &user.ID, Action: "file.revision.restore", ResourceType: "file", ResourceID: file.ID, ProjectID: project.ID, Metadata: model.JSONB{"source_revision_id": file.RevisionID, "revision_id": current.RevisionID}})
	Success(w, current)
}
