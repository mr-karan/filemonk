package web

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
)

type projectAuditView struct {
	ProjectView
	AuditTable auditTable
	Page       pageNav
}

func (s *Server) ProjectAuditPage(w http.ResponseWriter, r *http.Request) {
	project, permissions, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !permissions.CanViewAuditLogs {
		s.handleError(w, r, errForbidden)
		return
	}

	page := pageNumber(r)
	user := middleware.GetUserFromContext(r.Context())
	entries, total, err := s.deps.AuditRepo.List(r.Context(), repository.AuditQuery{
		ProjectID: &project.ID, Limit: pageSize, Offset: (page - 1) * pageSize,
		IncludePersonalDetails: project.PersonalOwnerID != nil && *project.PersonalOwnerID == user.ID,
	})
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	nav := makePageNav(r, page, total, pageSize)
	nav.PreviousLabel, nav.NextLabel = "Newer", "Older"
	view := s.projectPage(r, "Audit log | "+project.Name, "project."+project.Slug, project, permissions)
	s.render(w, r, "page-project-audit", projectAuditView{
		ProjectView: view,
		AuditTable:  makeAuditTable(entries, view.IsAdmin(), permissions.CanReadFolders && permissions.CanReadFiles, "project-audit-row"),
		Page:        nav,
	})
}
