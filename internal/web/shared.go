package web

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// SharedFolderPage browses a folder shared with the viewer.
//
// This exists because /p/{slug} requires project membership: a grantee is by
// definition not a member, so sending them there returns 403. Authorization
// here comes from the grant, scoped to the folder's own project.
func (s *Server) SharedFolderPage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "folderID"))
	if err != nil {
		s.handleError(w, r, errNotFound)
		return
	}

	folder, err := s.deps.Tree.GetFolder(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if folder == nil {
		s.handleError(w, r, errNotFound)
		return
	}

	project, err := s.deps.ProjectRepo.GetByID(r.Context(), folder.ProjectID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if project == nil {
		s.handleError(w, r, errNotFound)
		return
	}
	contents, err := s.deps.Files.ReadFolder(r.Context(), pageFileActor(r, files.SharedAccess), project, folder, true)
	if authorization.IsDenied(err) {
		s.handleError(w, r, errNotFound)
		return
	}
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	access := contents.Shared
	viewer := listing.Viewer{Surface: listing.Shared, Capabilities: access.Capabilities, Watched: s.watchedFolders(r, middleware.User(r.Context()))}

	data := folderView{
		Viewer:      viewer,
		MaxTTLDays:  s.deps.Settings.Get().FileTTLCap(project.PersonalOwnerID != nil),
		ProjectView: ProjectView{View: s.page(r, folder.Name, "shared"), Perms: access.Capabilities},
		Folder:      folder,
		ProjectName: project.Name,
		Role:        model.Role(access.Role),
		Crumbs:      s.sharedCrumbs(r, viewer, folder, access.RootPath),
	}
	data.Entries, data.Page = folderPage(r, contents.Entries(viewer, true))

	s.render(w, r, "page-folder", data)
}

// sharedCrumbs builds a trail that stops at the highest folder the viewer
// actually has a grant for. Walking to the project root would offer links
// they cannot open.
func (s *Server) sharedCrumbs(r *http.Request, viewer listing.Viewer, folder *model.Folder, sharedRoot string) []crumb {
	crumbs := []crumb{{Name: "Shared with me", URL: "/shared"}}

	ancestors, err := s.deps.Tree.GetAncestorDetails(r.Context(), folder.ProjectID, folder.Path)
	if err != nil {
		s.deps.Logger.Warn("failed to load shared breadcrumb", "error", err)
		ancestors = nil
	}
	for _, f := range ancestors {
		if f == nil || f.ParentID == nil {
			continue
		}

		if !repository.PathWithin(f.Path, sharedRoot) {
			continue
		}

		crumbs = append(crumbs, crumb{Name: f.Name, URL: viewer.FolderURL(f.ID)})
	}

	crumbs = append(crumbs, crumb{Name: folder.Name, URL: viewer.FolderURL(folder.ID)})
	crumbs[len(crumbs)-1].Last = true

	return crumbs
}

func pageFileActor(r *http.Request, access files.Access) files.Actor {
	ctx := r.Context()
	return files.Actor{Access: access, Principal: authorization.PrincipalFromUser(middleware.User(ctx)), Facts: middleware.RequestFacts(ctx)}
}
