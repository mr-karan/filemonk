package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

type TrashHandler struct {
	operations *files.Operations
	tree       *repository.TreeStore
}

func NewTrashHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
) *TrashHandler {
	return &TrashHandler{
		operations: operations,
		tree:       tree,
	}
}

func (h *TrashHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())

	entries, err := h.tree.ListTrash(r.Context(), project.ID, repository.TrashListLimit)
	if err != nil {
		InternalError(w, "failed to list trash")
		return
	}

	Success(w, entries)
}

// Restore puts one entry back where it came from, or as close to it as the
// live tree still allows.
func (h *TrashHandler) Restore(w http.ResponseWriter, r *http.Request) {
	project, entry, ok := h.resolve(w, r)
	if !ok {
		return
	}
	id := entry.ID

	name, err := h.operations.Restore(r.Context(), requestActor(r, files.ProjectAccess), project, entry)
	if err != nil {
		writeJSONFileError(w, err, "failed to restore")
		return
	}

	// The name is worth returning: a collision with something live means it
	// came back under a different one, and the user should be told which.
	Success(w, map[string]any{"id": id, "kind": entry.Kind, "name": name})
}

func (h *TrashHandler) Purge(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid trash entry ID")
		return
	}
	if err := h.operations.Purge(r.Context(), requestActor(r, files.ProjectAccess), project, id); err != nil {
		writeJSONFileError(w, err, "failed to purge")
		return
	}
	NoContent(w)
}

func (h *TrashHandler) resolve(w http.ResponseWriter, r *http.Request) (*model.Project, *repository.TrashEntry, bool) {
	project := middleware.Project(r.Context())

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid trash entry ID")
		return nil, nil, false
	}

	entry, err := h.tree.GetTrashEntry(r.Context(), project.ID, id)
	if err != nil {
		writeJSONFileError(w, err, "failed to get trash entry")
		return nil, nil, false
	}

	return project, entry, true
}
