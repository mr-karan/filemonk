package web

import (
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

// sharedFolderView renders a folder the viewer reached through a grant
// rather than through project membership.
type sharedFolderView struct {
	View
	Folder *model.Folder
	Role   model.Role
	// Perms is what Role permits, resolved once here so the template asks
	// about capabilities rather than re-deriving them from the role name.
	Perms   authorization.Capabilities
	Crumbs  []crumb
	Entries []entry
	// ProjectName labels where the folder lives, without implying the viewer
	// can open the project itself.
	ProjectName string
}

// SharedFolderPage browses a folder shared with the viewer.
//
// This exists because /p/{slug} requires project membership: a grantee is by
// definition not a member, so sending them there returns 403. Authorization
// here comes from the grant, scoped to the folder's own project.
func (s *Server) SharedFolderPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	id, err := uuid.Parse(chi.URLParam(r, "folderID"))
	if err != nil {
		s.handleError(w, r, errNotFound)
		return
	}

	folder, err := s.folderRepo.GetByID(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if folder == nil {
		s.handleError(w, r, errNotFound)
		return
	}

	role, ok, err := s.shareRepo.GetMaxRoleForFolderPath(r.Context(), user.ID, folder.ProjectID, folder.Path)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !ok {
		// Not shared with them, and not a member either — say "not found"
		// rather than "forbidden", so folder ids can't be probed.
		s.handleError(w, r, errNotFound)
		return
	}

	access, err := s.authorizationRepo.ResolveEffectiveAccess(
		r.Context(), user.ID, folder.ProjectID, string(authorization.ResourceFolder), &folder.ID,
	)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !access.HasBinding {
		s.handleError(w, r, errNotFound)
		return
	}
	capabilities := authorization.FromPermissionCodes(access.PermissionCodes)
	if !capabilities.CanReadFolders || !capabilities.CanReadFiles {
		s.handleError(w, r, errNotFound)
		return
	}

	folders, err := s.folderRepo.ListByParent(r.Context(), folder.ProjectID, &folder.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	files, err := s.fileRepo.ListByFolder(r.Context(), folder.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	entries := make([]entry, 0, len(folders)+len(files))
	for _, f := range folders {
		entries = append(entries, entry{
			ID:       f.ID,
			Name:     f.Name,
			IsFolder: true,
			Kind:     "folder",
			// Descend through the shared route: a grant on a folder covers
			// everything beneath it, but membership still doesn't exist.
			URL:      "/shared/folders/" + f.ID.String(),
			Modified: f.UpdatedAt,
		})
	}
	for _, f := range files {
		entries = append(entries, entry{
			ID:       f.ID,
			Name:     f.Name,
			Size:     f.SizeBytes,
			MimeType: f.MimeType,
			Kind:     FileKind(f.MimeType, f.Name),
			// The shared download endpoint authorises by grant, not by
			// project membership.
			URL:      "/api/v1/shared/files/" + f.ID.String() + "/download",
			Modified: f.UpdatedAt,
		})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsFolder != entries[j].IsFolder {
			return entries[i].IsFolder
		}
		left, right := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if left != right {
			return left < right
		}
		return entries[i].Name < entries[j].Name
	})

	data := sharedFolderView{
		View:    s.view(w, r, folder.Name, "shared"),
		Folder:  folder,
		Role:    role,
		Perms:   capabilities,
		Entries: entries,
		Crumbs:  s.sharedCrumbs(r, user.ID, folder),
	}

	if project, err := s.projectRepo.GetByID(r.Context(), folder.ProjectID); err == nil && project != nil {
		data.ProjectName = project.Name
	}

	s.render(w, r, "page-shared-folder", data)
}

// sharedCrumbs builds a trail that stops at the highest folder the viewer
// actually has a grant for. Walking to the project root would offer links
// they cannot open.
func (s *Server) sharedCrumbs(r *http.Request, userID uuid.UUID, folder *model.Folder) []crumb {
	crumbs := []crumb{{Name: "Shared with me", URL: "/shared"}}

	ancestors, err := s.folderRepo.GetAncestorDetails(r.Context(), folder.ProjectID, folder.Path)
	if err != nil {
		s.logger.Warn("failed to load shared breadcrumb", "error", err)
		ancestors = nil
	}
	paths := make([]string, 0, len(ancestors))
	for _, f := range ancestors {
		paths = append(paths, f.Path)
	}
	roles, err := s.shareRepo.GetMaxRolesForFolderPaths(r.Context(), userID, folder.ProjectID, paths)
	if err != nil {
		s.logger.Warn("failed to load shared breadcrumb roles", "error", err)
		roles = nil
	}

	for _, f := range ancestors {
		if f == nil || f.ParentID == nil {
			continue
		}

		// Only include ancestors the viewer can actually open.
		if _, ok := roles[f.Path]; !ok {
			continue
		}

		crumbs = append(crumbs, crumb{Name: f.Name, URL: "/shared/folders/" + f.ID.String()})
	}

	crumbs = append(crumbs, crumb{Name: folder.Name, URL: "/shared/folders/" + folder.ID.String()})
	crumbs[len(crumbs)-1].Last = true

	return crumbs
}
