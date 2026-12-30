package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

type PersonalWorkspaceHandler struct {
	workspaces *service.PersonalWorkspaceService
	projects   *repository.ProjectRepository
}

func NewPersonalWorkspaceHandler(workspaces *service.PersonalWorkspaceService, projects *repository.ProjectRepository) *PersonalWorkspaceHandler {
	return &PersonalWorkspaceHandler{workspaces: workspaces, projects: projects}
}

func (h *PersonalWorkspaceHandler) Open(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	project, err := h.workspaces.Open(r.Context(), user, middleware.RequestFacts(r.Context()))
	switch {
	case err != nil:
		InternalError(w, "failed to open personal workspace")
	case project == nil:
		httpx.Fail(w, http.StatusNotFound, "personal_workspace_not_found", "personal workspace unavailable", nil)
	default:
		Success(w, project)
	}
}

func (h *PersonalWorkspaceHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}
	rows, total, err := h.projects.ListPersonalWorkspaces(r.Context(), limit, offset)
	if err != nil {
		InternalError(w, "failed to list personal workspaces")
		return
	}
	List(w, rows, &Page{Total: total, Limit: limit, Offset: offset})
}

func (h *PersonalWorkspaceHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		BadRequest(w, "invalid workspace ID")
		return
	}

	user := middleware.GetUserFromContext(r.Context())
	project, err := h.projects.GetByID(r.Context(), id)
	switch {
	case err != nil:
		InternalError(w, "failed to load personal workspace")
		return
	case project == nil || project.PersonalOwnerID == nil:
		NotFound(w, "personal workspace")
		return
	case user.ID == *project.PersonalOwnerID:
		Forbidden(w, "owners cannot delete their own personal workspace")
		return
	}

	err = h.projects.RetirePersonalWorkspace(r.Context(), id, middleware.RequestFacts(r.Context()))
	switch {
	case errors.Is(err, repository.ErrProjectNotFound):
		NotFound(w, "personal workspace")
	case err != nil:
		InternalError(w, "failed to delete personal workspace")
	default:
		NoContent(w)
	}
}
