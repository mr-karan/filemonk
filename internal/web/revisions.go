package web

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

type revisionsView struct {
	ProjectView
	File         *model.File
	Revisions    []sqlc.ListFileRevisionsRow
	VersionLimit int
}

func (s *Server) RevisionsPage(w http.ResponseWriter, r *http.Request) {
	project, role, permissions, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !permissions.CanReadFiles {
		s.handleError(w, r, errForbidden)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.errorPage(w, r, 400, "Invalid file", "Invalid file ID")
		return
	}
	file, err := s.fileRepo.GetByIDForProject(r.Context(), id, project.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if file == nil {
		s.errorPage(w, r, 404, "File not found", "This file is no longer available.")
		return
	}
	versions, err := s.fileRepo.Revisions(r.Context(), project.ID, id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	user := middleware.GetUserFromContext(r.Context())
	data := revisionsView{ProjectView: NewProjectView("Version history", "project."+project.Slug, user, *project, role, permissions), File: file, Revisions: versions, VersionLimit: s.settings.Get().FileVersionLimit}
	data.Projects = s.sidebarProjects(r, user)
	s.render(w, r, "page-revisions", data)
}
