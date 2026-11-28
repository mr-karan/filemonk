package web

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/listing"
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
	Page     pageNav
}

// ProjectsPage lists the projects the viewer can open.
func (s *Server) ProjectsPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	var (
		projects []repository.AccessibleProject
		total    int
		err      error
	)
	page := pageNumber(r)
	offset := (page - 1) * pageSize
	if user.IsAdmin {
		all, count, listErr := s.deps.ProjectRepo.ListAll(r.Context(), pageSize, offset)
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
		projects, total, err = s.deps.ProjectRepo.ListAccessibleWithRoles(r.Context(), user.ID, pageSize, offset)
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

	stats, err := s.deps.ProjectRepo.GetProjectsStats(r.Context(), ids)
	if err != nil {
		// Usage figures are decoration; the list is still worth showing.
		s.deps.Logger.Warn("failed to load project stats", "error", err)
		stats = map[uuid.UUID]repository.ProjectStats{}
	}

	capabilitiesByProject, err := s.deps.Authorizer.ProjectListCapabilities(r.Context(), authorization.PrincipalFromUser(user), ids)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	cards := make([]projectCard, 0, len(projects))
	for _, project := range projects {
		card := projectCard{
			Project:  *project.Project,
			Role:     project.Role,
			RoleName: project.RoleName,
			Perms:    capabilitiesByProject[project.Project.ID],
		}
		if st, ok := stats[project.Project.ID]; ok {
			card.FileCount = st.FileCount
			card.StorageUsed = st.StorageUsed
		}

		cards = append(cards, card)
	}

	data := projectsView{
		View:     s.page(r, "Projects", "projects"),
		Projects: cards,
		Page:     makePageNav(r, page, total, pageSize),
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

type replaceTarget struct {
	Name       string    `json:"name"`
	FileID     uuid.UUID `json:"fileID"`
	RevisionID uuid.UUID `json:"revisionID"`
}

type folderView struct {
	ProjectView
	Viewer         listing.Viewer
	Role           model.Role
	ProjectName    string
	Public         *publicShareView
	Folder         *model.Folder
	Crumbs         []crumb
	Entries        []listing.Entry
	NumFiles       int
	NumDirs        int
	ReplaceTargets []replaceTarget
	// Query echoes the search box.
	Query         string
	SearchActive  bool
	SearchValues  url.Values
	SearchTotal   int
	SearchPage    pageNav
	SearchFilters []searchFilterLink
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

func (v folderView) FolderIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, v.NumDirs)
	for _, entry := range v.Entries {
		if entry.IsFolder {
			ids = append(ids, entry.ID)
		}
	}
	return ids
}

func (v folderView) CurrentURL() string {
	if v.Folder.ParentID == nil {
		return "/p/" + v.Project.Slug
	}
	return v.Viewer.FolderURL(v.Folder.ID)
}

// BrowserPage renders a folder's contents.
func (s *Server) BrowserPage(w http.ResponseWriter, r *http.Request) {
	project, capabilities, err := s.projectContext(r)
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

	var contents listing.Contents

	if filters.Active {
		result, searchErr := s.deps.Tree.SearchProject(r.Context(), project.ID, filters.PageQuery())
		err = searchErr
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		contents, total = listing.Contents{Files: result.Files, Folders: result.Folders}, result.Total
	} else {
		contents, err = listing.Read(r.Context(), s.deps.Tree, folder)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}

	var replaceTargets []replaceTarget
	if capabilities.CanUpload && capabilities.CanDeleteFiles {
		currentFiles := contents.Files
		if filters.Active {
			currentFiles, err = s.deps.Tree.ListByFolder(r.Context(), folder.ID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
		}
		replaceTargets = make([]replaceTarget, 0, len(currentFiles))
		for _, file := range currentFiles {
			replaceTargets = append(replaceTargets, replaceTarget{Name: file.Name, FileID: file.ID, RevisionID: file.RevisionID})
		}
	}

	viewer := listing.Viewer{Surface: listing.Project, Slug: project.Slug, Capabilities: capabilities}

	crumbs, err := s.breadcrumbs(r, viewer, project, folder)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := folderView{
		Viewer:         viewer,
		ProjectView:    s.projectPage(r, project.Name, "project."+project.Slug, project, capabilities),
		Folder:         folder,
		Crumbs:         crumbs,
		Entries:        contents.Entries(viewer, !filters.Active),
		NumFiles:       len(contents.Files),
		NumDirs:        len(contents.Folders),
		ReplaceTargets: replaceTargets,
		Query:          query,
		SearchActive:   filters.Active,
		SearchValues:   r.URL.Query(),
		SearchTotal:    total,
		SearchFilters:  searchFilterLinks(r.URL.Path, r.URL.Query()),
	}
	if filters.Active {
		data.SearchPage = searchPageNav(r, filters.Offset, filters.Limit, total)
	}

	// Only sharers need the group picker; skip the query for everyone else.
	if data.Perms.CanCreateShares {
		data.ShareGroups = s.shareGroups(r)
		data.ShareRoles = s.roleOptions(r.Context(), "share")
	}
	if data.Perms.CanManageMembers {
		data.ProjectRoles = s.roleOptions(r.Context(), "project")
	}

	s.render(w, r, "page-folder", data)
}

// resolveFolder returns the folder named in the URL, or the project root.
func (s *Server) resolveFolder(r *http.Request, projectID, userID uuid.UUID) (*model.Folder, error) {
	raw := chi.URLParam(r, "folderID")
	if raw == "" {
		return s.deps.Tree.GetRootFolder(r.Context(), projectID, userID)
	}

	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, errNotFound
	}

	folder, err := s.deps.Tree.GetFolder(r.Context(), id)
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
func (s *Server) breadcrumbs(r *http.Request, viewer listing.Viewer, project *model.Project, folder *model.Folder) ([]crumb, error) {
	base := "/p/" + project.Slug
	crumbs := []crumb{{Name: project.Name, URL: base}}

	if folder.ParentID == nil {
		crumbs[0].Last = true
		return crumbs, nil
	}

	// GetAncestorDetails returns strict ancestors with their names in one
	// query. The current folder is not included, so it is appended below.
	ancestors, err := s.deps.Tree.GetAncestorDetails(r.Context(), project.ID, folder.Path)
	if err != nil {
		return nil, err
	}

	for _, f := range ancestors {
		// Skip the root folder; the project name already stands for it.
		if f == nil || f.ParentID == nil {
			continue
		}
		crumbs = append(crumbs, crumb{Name: f.Name, URL: viewer.FolderURL(f.ID)})
	}

	crumbs = append(crumbs, crumb{
		Name: folder.Name,
		URL:  viewer.FolderURL(folder.ID),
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
	project, capabilities, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !capabilities.CanViewTrash {
		s.handleError(w, r, errForbidden)
		return
	}

	rows, err := s.deps.Tree.ListTrash(r.Context(), project.ID, repository.TrashListLimit)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	entries := make([]trashEntry, 0, len(rows))
	for _, row := range rows {
		e := trashEntry{
			ID:           row.ID,
			Name:         row.Name,
			IsFolder:     row.Kind == model.ResourceTypeFolder,
			Size:         row.SizeBytes,
			OriginalPath: row.OriginalPath,
			DeletedAt:    row.DeletedAt,
		}

		e.Kind = "folder"
		if !e.IsFolder {
			e.Kind = listing.FileKind("", row.Name)
		}

		// The account may have been removed since; the deletion still happened.
		e.DeletedByName = "Unknown"
		if row.DeletedByName != nil {
			e.DeletedByName = *row.DeletedByName
		}

		entries = append(entries, e)
	}

	data := trashView{
		ProjectView:   s.projectPage(r, "Trash · "+project.Name, "project."+project.Slug+".trash", project, capabilities),
		Entries:       entries,
		RetentionDays: s.deps.Settings.Get().TrashRetentionDays,
	}

	s.render(w, r, "page-trash", data)
}

// ---------------------------------------------------------------------------
// Shared with me
// ---------------------------------------------------------------------------

// sharedEntry is a file or folder someone granted the viewer access to,
// carrying the project it lives in so the row is self-explanatory.
type sharedEntry struct {
	listing.Entry
	RoleName    string
	ProjectName string
	FolderPath  string
}

type sharedView struct {
	View
	Entries []sharedEntry
	Page    pageNav
}

// SharedPage lists files and folders shared with the viewer from projects
// they are not a member of.
func (s *Server) SharedPage(w http.ResponseWriter, r *http.Request) {
	user := middleware.GetUserFromContext(r.Context())

	page := pageNumber(r)
	offset := (page - 1) * pageSize
	folders, folderCount, err := s.deps.ShareRepo.ListSharedFolders(r.Context(), user.ID, pageSize, offset)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	files, fileCount, err := s.deps.ShareRepo.ListSharedFiles(r.Context(), user.ID, pageSize-len(folders), max(0, offset-folderCount))
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	entries := make([]sharedEntry, 0, len(files)+len(folders))
	viewer := listing.Viewer{Surface: listing.Shared, Capabilities: authorization.Capabilities{CanDownload: true}}
	for _, sf := range folders {
		if sf.Folder != nil {
			entries = append(entries, sharedEntry{
				Entry: viewer.Folder(sf.Folder), RoleName: sf.RoleName,
				ProjectName: sf.ProjectName, FolderPath: sf.Folder.Path,
			})
		}
	}
	for _, sf := range files {
		if sf.File != nil {
			entries = append(entries, sharedEntry{
				Entry: viewer.File(sf.File), RoleName: sf.RoleName,
				ProjectName: sf.ProjectName, FolderPath: sf.FolderPath,
			})
		}
	}
	slices.SortStableFunc(entries, func(a, b sharedEntry) int { return listing.Compare(a.Entry, b.Entry) })

	data := sharedView{
		View:    s.page(r, "Shared with me", "shared"),
		Page:    makePageNav(r, page, folderCount+fileCount, pageSize),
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
	tokens, total, err := s.deps.PATRepo.ListByUser(r.Context(), user.ID, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := tokensView{
		View:   s.page(r, "Access tokens", "tokens"),
		Tokens: derefAll(tokens),
		Page:   makePageNav(r, page, total, pageSize),
	}

	s.render(w, r, "page-tokens", data)
}

// shareGroups loads the groups the share dialog can offer. A failure
// degrades the picker rather than the page, so the listing still renders.
func (s *Server) shareGroups(r *http.Request) []model.Group {
	groups, err := s.allGroups(r.Context())
	if err != nil {
		s.deps.Logger.Warn("failed to list groups for share dialog", "error", err)
		return nil
	}

	return derefAll(groups)
}

func (s *Server) allGroups(ctx context.Context) ([]*model.Group, error) {
	var groups []*model.Group
	for offset := 0; ; offset += pageSize {
		batch, total, err := s.deps.GroupRepo.List(ctx, "", pageSize, offset)
		if err != nil {
			return nil, err
		}
		groups = append(groups, batch...)
		if len(groups) >= total || len(batch) < pageSize {
			return groups, nil
		}
	}
}
