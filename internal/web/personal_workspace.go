package web

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
)

func (s *Server) PersonalWorkspacePage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())
	project, err := s.deps.PersonalWorkspace.Open(r.Context(), user, middleware.RequestFacts(r.Context()))
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if project == nil {
		s.handleError(w, r, errNotFound)
		return
	}
	http.Redirect(w, r, "/p/"+project.Slug, http.StatusSeeOther)
}

type personalWorkspacesView struct {
	View
	Workspaces []repository.PersonalWorkspaceSummary
	Total      int
	Page       pageNav
}

func (s *Server) AdminPersonalWorkspacesPage(w http.ResponseWriter, r *http.Request) {
	page := pageNumber(r)
	rows, total, err := s.deps.ProjectRepo.ListPersonalWorkspaces(r.Context(), pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	s.render(w, r, "page-admin-personal-workspaces", personalWorkspacesView{
		View:       s.page(r, "Personal workspaces", "admin.personal-workspaces"),
		Workspaces: rows, Total: total, Page: makePageNav(r, page, total, pageSize),
	})
}
