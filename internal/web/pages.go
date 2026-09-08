package web

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/search"
)

// ---------------------------------------------------------------------------
// Projects
// ---------------------------------------------------------------------------

// projectCard is one project as shown on the index, with its usage rolled in.
type projectCard struct {
	model.Project
	FileCount   int
	StorageUsed int64
	Role        model.Role
	RoleName    string
	Perms       authorization.Capabilities
}

type projectsView struct {
	View
	Projects []projectCard
	Total    int
}

// ProjectsPage lists the projects the viewer can open.
func (s *Server) ProjectsPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	var (
		projects []repository.AccessibleProject
		total    int
		err      error
	)
	if user.IsAdmin {
		all, count, listErr := s.projectRepo.ListAll(r.Context(), 200, 0)
		err = listErr
		total = count
		projects = make([]repository.AccessibleProject, 0, len(all))
		for _, project := range all {
			projects = append(projects, repository.AccessibleProject{
				Project:  project,
				Role:     model.RoleAdmin,
				RoleName: "Instance admin",
			})
		}
	} else {
		projects, total, err = s.projectRepo.ListAccessibleWithRoles(r.Context(), user.ID, 200, 0)
	}
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	// One batched stats query rather than two per project.
	ids := make([]uuid.UUID, 0, len(projects))
	for _, project := range projects {
		ids = append(ids, project.Project.ID)
	}

	stats, err := s.projectRepo.GetProjectsStats(r.Context(), ids)
	if err != nil {
		// Usage figures are decoration; the list is still worth showing.
		s.logger.Warn("failed to load project stats", "error", err)
		stats = map[uuid.UUID]repository.ProjectStats{}
	}

	accessByProject := make(map[uuid.UUID]repository.EffectiveAccess, len(ids))
	if !user.IsAdmin {
		accessByProject, err = s.authorizationRepo.ResolveEffectiveProjectAccessFor(r.Context(), user.ID, ids)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}

	cards := make([]projectCard, 0, len(projects))
	for _, project := range projects {
		capabilities := authorization.ProjectAdminCapabilities()
		if !user.IsAdmin {
			capabilities = authorization.FromPermissionCodes(accessByProject[project.Project.ID].PermissionCodes)
		}
		card := projectCard{
			Project:  *project.Project,
			Role:     project.Role,
			RoleName: project.RoleName,
			Perms:    capabilities,
		}
		if st, ok := stats[project.Project.ID]; ok {
			card.FileCount = st.FileCount
			card.StorageUsed = st.StorageUsed
		}

		cards = append(cards, card)
	}

	data := projectsView{
		View:     s.view(w, r, "Projects", "projects"),
		Projects: cards,
		Total:    total,
	}

	s.render(w, r, "page-projects", data)
}

// ---------------------------------------------------------------------------
// File browser
// ---------------------------------------------------------------------------

// crumb is one hop in the breadcrumb trail.
type crumb struct {
	Name string
	URL  string
	Last bool
}

// entry is a folder or file row, normalised so the template renders both
// through one partial.
type entry struct {
	RevisionID uuid.UUID
	FolderID   uuid.UUID
	ID         uuid.UUID
	Name       string
	IsFolder   bool
	Size       int64
	MimeType   string
	Kind       string
	URL        string
	Modified   any
	// ExpiresAt is when a file will be reaped; nil means it is kept
	// indefinitely. For a folder this is its default for new uploads,
	// expressed as a day count in TTLDays instead.
	ExpiresAt *time.Time
	TTLDays   *int
}

type browserView struct {
	ProjectView
	Folder   *model.Folder
	Crumbs   []crumb
	Entries  []entry
	NumFiles int
	NumDirs  int
	// Query echoes the search box.
	Query           string
	SearchActive    bool
	SearchValues    url.Values
	SearchTotal     int
	SearchPrevious  string
	SearchNext      string
	SearchFilters   []searchFilterLink
	SearchUploaders []repository.SearchUploader
	// ShareGroups populates the share dialog's group picker. Groups are
	// few and already visible to members, so they ship with the page.
	// People are searched on demand instead — embedding the directory would
	// hand every name and email to anyone who can share.
	ShareGroups []model.Group
	// ProjectRoles and ShareRoles are the assignable definitions, rather than
	// an enum baked into the page script. A custom role is therefore usable as
	// soon as an administrator creates it.
	ProjectRoles []repository.RoleDefinition
	ShareRoles   []repository.RoleDefinition
}

// BrowserPage renders a folder's contents.
func (s *Server) BrowserPage(w http.ResponseWriter, r *http.Request) {
	project, role, capabilities, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !capabilities.CanReadFolders || !capabilities.CanReadFiles {
		s.handleError(w, r, errForbidden)
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	// No folder in the URL means the project root.
	folder, err := s.resolveFolder(r, project.ID, user.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	// A search looks through the whole project, not just this folder — that
	// is what people expect from a search box, and scoping it to the current
	// folder would make it useless for finding a misplaced file.
	filters, err := search.Parse(r.URL.Query())
	if err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Invalid search filters", err.Error())
		return
	}
	query := filters.Query
	total := 0

	var (
		folders []*model.Folder
		files   []*model.File
	)

	if filters.Active {
		result, searchErr := s.fileRepo.SearchProject(r.Context(), project.ID, filters)
		err = searchErr
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		files, folders, total = result.Files, result.Folders, result.Total
	} else {
		folders, err = s.folderRepo.ListByParent(r.Context(), project.ID, &folder.ID)
		if err != nil {
			s.handleError(w, r, err)
			return
		}

		files, err = s.fileRepo.ListByFolder(r.Context(), folder.ID)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}

	entries := make([]entry, 0, len(folders)+len(files))
	for _, f := range folders {
		entries = append(entries, entry{
			ID:       f.ID,
			Name:     f.Name,
			IsFolder: true,
			Kind:     "folder",
			URL:      "/p/" + project.Slug + "/folders/" + f.ID.String(),
			Modified: f.UpdatedAt,
			TTLDays:  f.DefaultTTLDays,
		})
	}
	for _, f := range files {
		entries = append(entries, entry{
			ID:         f.ID,
			Name:       f.Name,
			Size:       f.SizeBytes,
			MimeType:   f.MimeType,
			RevisionID: f.RevisionID,
			FolderID:   f.FolderID,
			Kind:       FileKind(f.MimeType, f.Name),
			URL:        "/api/v1/projects/" + project.Slug + "/files/" + f.ID.String() + "/download",
			Modified:   f.UpdatedAt,
			ExpiresAt:  f.ExpiresAt,
		})
	}

	// Folders first, then files, each alphabetical — the convention every
	// file manager uses, so it needs no explanation in the UI.
	if !filters.Active {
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
	}

	crumbs, err := s.breadcrumbs(r, project, folder)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := browserView{
		ProjectView:   NewProjectView(project.Name, "project."+project.Slug, user, *project, role, capabilities),
		Folder:        folder,
		Crumbs:        crumbs,
		Entries:       entries,
		NumFiles:      len(files),
		NumDirs:       len(folders),
		Query:         query,
		SearchActive:  filters.Active,
		SearchValues:  r.URL.Query(),
		SearchTotal:   total,
		SearchFilters: searchFilterLinks(r.URL.Path, r.URL.Query()),
	}
	if filters.Active {
		if filters.Offset > 0 {
			data.SearchPrevious = searchPageURL(r.URL.Path, r.URL.Query(), max(0, filters.Offset-filters.Limit))
		}
		if filters.Offset+filters.Limit < total && filters.Offset+filters.Limit <= search.MaxOffset {
			data.SearchNext = searchPageURL(r.URL.Path, r.URL.Query(), filters.Offset+filters.Limit)
		}
	}
	data.SearchUploaders, err = s.fileRepo.SearchUploaders(r.Context(), project.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	data.Projects = s.sidebarProjects(r, user)

	// Only sharers need the group picker; skip the query for everyone else.
	if data.Perms.CanCreateShares {
		data.ShareGroups = s.shareGroups(r)
		data.ShareRoles = s.roleOptions(r.Context(), "share")
	}
	if data.Perms.CanManageMembers {
		data.ProjectRoles = s.roleOptions(r.Context(), "project")
	}

	s.render(w, r, "page-browser", data)
}

// resolveFolder returns the folder named in the URL, or the project root.
func (s *Server) resolveFolder(r *http.Request, projectID, userID uuid.UUID) (*model.Folder, error) {
	raw := chi.URLParam(r, "folderID")
	if raw == "" {
		return s.folderRepo.GetRootFolder(r.Context(), projectID, userID)
	}

	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, errNotFound
	}

	folder, err := s.folderRepo.GetByID(r.Context(), id)
	if err != nil {
		return nil, err
	}

	// Guard against reaching another project's folder by ID.
	if folder == nil || folder.ProjectID != projectID {
		return nil, errNotFound
	}

	return folder, nil
}

// breadcrumbs builds the trail from the project root down to folder.
func (s *Server) breadcrumbs(r *http.Request, project *model.Project, folder *model.Folder) ([]crumb, error) {
	base := "/p/" + project.Slug
	crumbs := []crumb{{Name: project.Name, URL: base}}

	if folder.ParentID == nil {
		crumbs[0].Last = true
		return crumbs, nil
	}

	// GetAncestorDetails returns strict ancestors with their names in one
	// query. The current folder is not included, so it is appended below.
	ancestors, err := s.folderRepo.GetAncestorDetails(r.Context(), project.ID, folder.Path)
	if err != nil {
		return nil, err
	}

	for _, f := range ancestors {
		// Skip the root folder; the project name already stands for it.
		if f == nil || f.ParentID == nil {
			continue
		}
		crumbs = append(crumbs, crumb{Name: f.Name, URL: base + "/folders/" + f.ID.String()})
	}

	crumbs = append(crumbs, crumb{
		Name: folder.Name,
		URL:  base + "/folders/" + folder.ID.String(),
	})

	crumbs[len(crumbs)-1].Last = true

	return crumbs, nil
}

// ---------------------------------------------------------------------------
// Trash
// ---------------------------------------------------------------------------

// trashEntry is one deleted thing, normalised for the table the same way
// browser entries are.
type trashEntry struct {
	ID            uuid.UUID
	Name          string
	IsFolder      bool
	Kind          string
	Size          int64
	OriginalPath  string
	DeletedByName string
	DeletedAt     time.Time
}

type trashView struct {
	ProjectView
	Entries []trashEntry
	// RetentionDays is how long an entry stays restorable. 0 means the trash
	// is kept until someone empties it.
	RetentionDays int
}

// TrashPage lists what has been deleted from a project and is still
// restorable.
func (s *Server) TrashPage(w http.ResponseWriter, r *http.Request) {
	project, role, capabilities, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !capabilities.CanViewTrash {
		s.handleError(w, r, errForbidden)
		return
	}

	user := middleware.GetUserFromContext(r.Context())

	rows, err := s.trashRepo.List(r.Context(), project.ID, repository.TrashListLimit)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	entries := make([]trashEntry, 0, len(rows))
	for _, row := range rows {
		e := trashEntry{
			ID:           row.ID,
			Name:         row.Name,
			IsFolder:     row.Kind == repository.TrashKindFolder,
			Size:         row.SizeBytes,
			OriginalPath: row.OriginalPath,
			DeletedAt:    row.DeletedAt,
		}

		e.Kind = "folder"
		if !e.IsFolder {
			e.Kind = FileKind("", row.Name)
		}

		// The account may have been removed since; the deletion still happened.
		e.DeletedByName = "Unknown"
		if row.DeletedByName != nil {
			e.DeletedByName = *row.DeletedByName
		}

		entries = append(entries, e)
	}

	data := trashView{
		ProjectView:   NewProjectView("Trash · "+project.Name, "project."+project.Slug+".trash", user, *project, role, capabilities),
		Entries:       entries,
		RetentionDays: s.settings.Get().TrashRetentionDays,
	}
	data.Projects = s.sidebarProjects(r, user)

	s.render(w, r, "page-trash", data)
}

// ---------------------------------------------------------------------------
// Shared with me
// ---------------------------------------------------------------------------

// sharedEntry is a file or folder someone granted the viewer access to,
// carrying the project it lives in so the row is self-explanatory.
type sharedEntry struct {
	entry
	Role        model.Role
	RoleName    string
	ProjectName string
	ProjectSlug string
	FolderPath  string
}

type sharedView struct {
	View
	Entries []sharedEntry
}

// SharedPage lists files and folders shared with the viewer from projects
// they are not a member of.
func (s *Server) SharedPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	files, _, err := s.shareRepo.ListSharedFiles(r.Context(), user.ID, 100, 0)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	folders, _, err := s.shareRepo.ListSharedFolders(r.Context(), user.ID, 100, 0)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	entries := make([]sharedEntry, 0, len(files)+len(folders))

	for _, sf := range folders {
		if sf.Folder == nil {
			continue
		}
		entries = append(entries, sharedEntry{
			entry: entry{
				ID:       sf.Folder.ID,
				Name:     sf.Folder.Name,
				IsFolder: true,
				Kind:     "folder",
				// Grantees are not project members, so /p/{slug} would 403.
				// This route authorises from the grant instead.
				URL:      "/shared/folders/" + sf.Folder.ID.String(),
				Modified: sf.Folder.UpdatedAt,
			},
			Role:        sf.Role,
			RoleName:    sf.RoleName,
			ProjectName: sf.ProjectName,
			ProjectSlug: sf.ProjectSlug,
			FolderPath:  sf.Folder.Path,
		})
	}

	for _, sf := range files {
		if sf.File == nil {
			continue
		}
		entries = append(entries, sharedEntry{
			entry: entry{
				ID:       sf.File.ID,
				Name:     sf.File.Name,
				Size:     sf.File.SizeBytes,
				MimeType: sf.File.MimeType,
				Kind:     FileKind(sf.File.MimeType, sf.File.Name),
				// Shared files download through the shared endpoint, which
				// authorises via the grant rather than project membership.
				URL:      "/api/v1/shared/files/" + sf.File.ID.String() + "/download",
				Modified: sf.File.UpdatedAt,
			},
			Role:        sf.Role,
			RoleName:    sf.RoleName,
			ProjectName: sf.ProjectName,
			ProjectSlug: sf.ProjectSlug,
			FolderPath:  sf.FolderPath,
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

	data := sharedView{
		View:    s.view(w, r, "Shared with me", "shared"),
		Entries: entries,
	}

	s.render(w, r, "page-shared", data)
}

// ---------------------------------------------------------------------------
// Tokens
// ---------------------------------------------------------------------------

type tokensView struct {
	View
	Tokens []model.PersonalAccessToken
	Page   pageNav
}

// TokensPage lists the viewer's personal access tokens.
func (s *Server) TokensPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	page := pageNumber(r)
	tokens, total, err := s.patRepo.ListByUser(r.Context(), user.ID, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := tokensView{
		View:   s.view(w, r, "Access tokens", "tokens"),
		Tokens: derefAll(tokens),
		Page:   makePageNav(r, page, total),
	}

	s.render(w, r, "page-tokens", data)
}

// shareGroups loads the groups the share dialog can offer. A failure
// degrades the picker rather than the page, so the listing still renders.
func (s *Server) shareGroups(r *http.Request) []model.Group {
	groups, _, err := s.groupRepo.List(r.Context(), "", 200, 0)
	if err != nil {
		s.logger.Warn("failed to list groups for share dialog", "error", err)
		return nil
	}

	return derefAll(groups)
}
