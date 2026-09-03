package handler

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

// TrashHandler serves a project's trash: what was deleted, putting it back,
// and destroying it early.
type TrashHandler struct {
	trashRepo      *repository.TrashRepository
	storageManager *storage.Manager
	auditService   *service.AuditService
	// deletions retires the objects a purge unreferences. Nothing here removes
	// bytes directly; see repository.ObjectDeletionGrace.
	deletions *repository.ObjectDeletionRepository
	logger    *slog.Logger
}

func NewTrashHandler(
	trashRepo *repository.TrashRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	deletions *repository.ObjectDeletionRepository,
	logger *slog.Logger,
) *TrashHandler {
	return &TrashHandler{
		trashRepo:      trashRepo,
		storageManager: storageManager,
		auditService:   auditService,
		deletions:      deletions,
		logger:         logger.With("component", "trash_handler"),
	}
}

// List returns what is in the project's trash.
func (h *TrashHandler) List(w http.ResponseWriter, r *http.Request) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		NotFound(w, "project not found")
		return
	}

	entries, err := h.trashRepo.List(r.Context(), project.ID, repository.TrashListLimit)
	if err != nil {
		InternalError(w, "failed to list trash")
		return
	}

	Success(w, entries)
}

// Restore puts one entry back where it came from, or as close to it as the
// live tree still allows.
func (h *TrashHandler) Restore(w http.ResponseWriter, r *http.Request) {
	project, user, entry, ok := h.resolve(w, r)
	if !ok {
		return
	}
	id := entry.ID

	name, err := h.trashRepo.Restore(r.Context(), project.ID, id, entry.Kind)
	if err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "trash entry not found")
			return
		}
		// Trashed rows do not count toward the quota, so restoring re-admits
		// bytes the project is not currently being charged for. Saying why
		// matters here: the fix is to free space, and a generic failure would
		// send someone looking at the wrong thing.
		if errors.Is(err, repository.ErrQuotaExceeded) {
			Error(w, http.StatusInsufficientStorage,
				"restoring this would exceed the project's storage quota; free space first")
			return
		}
		InternalError(w, "failed to restore")
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       entry.Kind + ".restore",
		ResourceType: entry.Kind,
		ResourceID:   id,
		ProjectID:    project.ID,
		Metadata: model.JSONB{
			"original_path": entry.OriginalPath,
			"restored_as":   name,
		},
	})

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

	// The rows go first. If the object delete fails afterwards the key is
	// logged and the reconciler's counterpart problem — an object with no row —
	// is at least visible; if the rows had gone second, a failed row delete
	// would leave a trash entry whose restore hands back a broken file.
	keys, err := h.trashRepo.Purge(r.Context(), project.ID, id, entry.Kind)
	if err != nil {
		if errors.Is(err, repository.ErrTrashEntryNotFound) {
			NotFound(w, "trash entry not found")
			return
		}
		InternalError(w, "failed to purge")
		return
	}

	h.auditService.Log(r.Context(), &service.AuditEntry{
		UserID:       &user.ID,
		Action:       entry.Kind + ".purge",
		ResourceType: entry.Kind,
		ResourceID:   id,
		ProjectID:    project.ID,
		Metadata: model.JSONB{
			"original_path": entry.OriginalPath,
			"objects":       len(keys),
		},
	})

	// Queued rather than deleted here. The rows are committed, so the objects
	// are already unreferenced — but a goroutine that dies with the process
	// loses both the deletes and any record of them, and an object removed
	// during a backup's object-copy step is missing from a backup whose dump
	// still references it. The queue is durable and holds the bytes past any
	// reasonable backup window.
	if len(keys) > 0 {
		if err := h.deletions.Enqueue(r.Context(), project.StorageBackend, keys); err != nil {
			h.logger.Error("failed to queue object deletions after a purge",
				"project", project.ID, "objects", len(keys), "error", err)
		}
	}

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

	entry, err := h.trashRepo.Get(r.Context(), project.ID, id)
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
