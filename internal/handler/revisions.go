package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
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
	rows, err := h.tree.Revisions(r.Context(), project.ID, id)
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

func (h *FileHandler) revisionObject(w http.ResponseWriter, r *http.Request) (*model.Project, *model.RevisionObject) {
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
	file, err := h.tree.RevisionObject(r.Context(), project.ID, id, revisionID)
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
	download, err := h.operations.Download(r.Context(), requestActor(r, files.ProjectAccess), project, file.FileID, file.FileContent, file.RevisionID)
	if err != nil {
		writeJSONFileError(w, err, downloadErrors)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	serveDownload(w, r, nil, download)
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

	current, err := h.operations.RestoreRevision(r.Context(), requestActor(r, files.ProjectAccess), project, file, input.ExpectedRevisionID)
	if err != nil {
		writeJSONFileError(w, err, revisionRestoreErrors)
		return
	}
	Success(w, current)
}
