package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// TrashHandler serves a project's trash: what was deleted, putting it back,
// and destroying it early.
type TrashHandler struct {
	operations   *files.Operations
	tree         *repository.TreeStore
	auditService *service.AuditService
}

func NewTrashHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
	auditService *service.AuditService,
) *TrashHandler {
	return &TrashHandler{
		operations:   operations,
		tree:         tree,
		auditService: auditService,
	}
}

// List returns what is in the project's trash.
func (h *TrashHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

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
	project, _, entry, ok := h.resolve(w, r)
	if !ok {
		return
	}
	id := entry.ID

	name, err := h.operations.Restore(r.Context(), requestActor(r, files.ProjectAccess), project.ID, entry)
	if err != nil {
		writeJSONFileError(w, err, restoreErrors)
		return
	}

	// The name is worth returning: a collision with something live means it
	// came back under a different one, and the user should be told which.
	Success(w, map[string]any{"id": id, "kind": entry.Kind, "name": name})
}

// Purge destroys one entry now, rather than waiting out retention. Gated on
// project admin: this is the one action in the trash that cannot be undone.
func (h *TrashHandler) Purge(w http.ResponseWriter, r *http.Request) {
	project, user, entry, ok := h.resolve(w, r)
	if !ok {
		return
	}
	id := entry.ID

	keys, err := h.tree.Purge(
		r.Context(), project.ID, id, entry.Kind,
	)
	if err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "trash entry not found")
			return
		}
		InternalError(w, "failed to purge")
		return
	}

	action := model.AuditFilePurge
	if entry.Kind == model.ResourceTypeFolder {
		action = model.AuditFolderPurge
	}
	h.auditService.Log(middleware.RequestFacts(r.Context()), service.AuditEntry{
		UserID:       &user.ID,
		Action:       action,
		ResourceType: string(entry.Kind),
		ResourceID:   id,
		ProjectID:    project.ID,
		Metadata: model.JSONB{
			"original_path": entry.OriginalPath,
			"objects":       len(keys),
		},
	})

	NoContent(w)
}

// resolve pulls apart the opening of Restore and Purge: the project and user
// from the request context, the id from the URL, and the trash entry itself.
// It writes the failure response and returns false, so a caller's first act is
// to return.
//
// Both handlers began with the same twenty-two lines and differed only in the
// error string at the end. That is the sort of preamble that stays in step
// until the day someone changes the authorization on one of them.
func (h *TrashHandler) resolve(w http.ResponseWriter, r *http.Request) (*model.Project, *model.User, *repository.TrashEntry, bool) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return nil, nil, nil, false
	}

	user := middleware.GetUserFromContext(r.Context())

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid trash entry ID")
		return nil, nil, nil, false
	}

	entry, err := h.tree.GetTrashEntry(r.Context(), project.ID, id)
	if err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "trash entry not found")
			return nil, nil, nil, false
		}
		InternalError(w, "failed to get trash entry")
		return nil, nil, nil, false
	}

	return project, user, entry, true
}
