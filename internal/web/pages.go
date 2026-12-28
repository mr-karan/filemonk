package web

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/search"
)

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
		all, count, listErr := s.deps.ProjectRepo.ListAllFor(r.Context(), user.ID, pageSize, offset)
		err = listErr
		total = count
		projects = make([]repository.AccessibleProject, 0, len(all))
		for _, project := range all {
			roleName := "Instance admin"
			if project.PersonalOwnerID != nil {
				roleName = "Owner"
			}
			projects = append(projects, repository.AccessibleProject{
				Project:  project,
				Role:     model.RoleAdmin,
				RoleName: roleName,
			})
		}
	} else {
		projects, total, err = s.deps.ProjectRepo.ListAccessibleWithRoles(r.Context(), user.ID, pageSize, offset)
	}
	if err != nil {
		s.handleError(w, r, err)
		return
	}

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

type crumb struct {
	Name string
	URL  string
	Last bool
}

type folderView struct {
	ProjectView
	MaxTTLDays     int
	Viewer         listing.Viewer
	Role           model.Role
	ProjectName    string
	Folder         *model.Folder
	Crumbs         []crumb
	RootID         uuid.UUID
	Entries        []listing.Entry
	NumFiles       int
	NumDirs        int
	DefaultTTLDays int
	Query          string
	SearchActive   bool
	SearchValues   url.Values
	SearchTotal    int
	Page           pageNav
	Sort           string
	Desc           bool
	SearchFilters  []searchFilterLink
	SearchUploader string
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

// Watch is the open folder in the shape of a row, for its own menu.
func (v folderView) Watch() listing.Entry {
	entry := v.Viewer.Folder(v.Folder)
	entry.Name = cmp.Or(entry.Name, v.Project.Name, v.ProjectName)
	return entry
}

func (v folderView) CurrentURL() string {
	if v.Viewer.Surface == listing.Project && v.Folder.ParentID == nil {
		return "/p/" + v.Project.Slug
	}
	return v.Viewer.FolderURL(v.Folder.ID)
}

// folderPageSize also decides whether the browser or the server sorts a folder:
// the browser can only sort one that fits on a page. It equals the ZIP selection
// limit, so a full page can be selected and downloaded.
const folderPageSize = 200

// folderPage picks the requested page. A page past the end, as after deleting
// everything on the last one, shows the last page.
func folderPage(r *http.Request, entries []listing.Entry) ([]listing.Entry, pageNav) {
	total := len(entries)
	page := min(pageNumber(r), max(1, (total+folderPageSize-1)/folderPageSize))
	start := (page - 1) * folderPageSize
	return entries[start:min(start+folderPageSize, total)], makePageNav(r, page, total, folderPageSize)
}

func folderSort(r *http.Request) (key string, desc bool) {
	key = r.URL.Query().Get("sort")
	if key != "size" && key != "modified" {
		key = "name"
	}
	return key, r.URL.Query().Get("dir") == "desc"
}

// SortURL starts again at the first page. The active column flips direction.
func (v folderView) SortURL(key string) string {
	query := url.Values{"sort": {key}}
	if key == v.Sort && !v.Desc {
		query.Set("dir", "desc")
	}
	return v.CurrentURL() + "?" + query.Encode()
}

func (v folderView) AriaSort(key string) string {
	switch {
	case key != v.Sort:
		return "none"
	case v.Desc:
		return "descending"
	default:
		return "ascending"
	}
}

func (s *Server) BrowserPage(w http.ResponseWriter, r *http.Request) {
	project, capabilities, err := s.projectContext(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if !capabilities.CanReadFolders || !capabilities.CanReadFiles {
		// Every project link points here. A role that grants the audit log or
		// webhooks but not the files lands on a page it can open.
		if chi.URLParam(r, "folderID") == "" {
			if capabilities.CanViewAuditLogs {
				http.Redirect(w, r, "/p/"+project.Slug+"/audit", http.StatusSeeOther)
				return
			}
			if capabilities.CanManageWebhooks {
				http.Redirect(w, r, "/p/"+project.Slug+"/webhooks", http.StatusSeeOther)
				return
			}
		}
		s.handleError(w, r, errForbidden)
		return
	}

	user := middleware.GetUserFromContext(r.Context())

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
		result, searchErr := s.deps.Tree.SearchProject(r.Context(), project.ID, filters.SearchQuery)
		err = searchErr
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		contents, total = listing.Contents{Files: result.Files, Folders: result.Folders}, result.Total
	} else {
		read, err := s.deps.Files.ReadFolder(r.Context(), pageFileActor(r, files.ProjectAccess), project, folder, true)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		contents = read.Contents
	}

	viewer := listing.Viewer{Surface: listing.Project, Slug: project.Slug, Capabilities: capabilities, Watched: s.watchedFolders(r, user)}

	crumbs, rootID, err := s.breadcrumbs(r, viewer, project, folder)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := folderView{
		Viewer:       viewer,
		MaxTTLDays:   s.deps.Settings.Get().FileTTLCap(project.PersonalOwnerID != nil),
		ProjectView:  s.projectPage(r, project.Name, "project."+project.Slug, project, capabilities),
		Folder:       folder,
		Crumbs:       crumbs,
		RootID:       rootID,
		Entries:      contents.Entries(viewer, !filters.Active),
		NumFiles:     len(contents.Files),
		NumDirs:      len(contents.Folders),
		Query:        query,
		SearchActive: filters.Active,
		SearchValues: r.URL.Query(),
		SearchTotal:  total,
	}
	if filters.Active {
		data.Page = searchPageNav(r, filters.Offset, filters.PageSize, total)
		data.SearchUploader, err = s.searchUploaderName(r.Context(), project.ID, filters.Uploader)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		data.SearchFilters = searchFilterLinks(r.URL.Path, r.URL.Query(), data.SearchUploader)
	} else {
		data.Sort, data.Desc = folderSort(r)
		listing.Sort(data.Entries, data.Sort, data.Desc)
		data.Entries, data.Page = folderPage(r, data.Entries)
		if capabilities.CanUpload {
			data.DefaultTTLDays = s.deps.Limits.InheritedTTLDays(r.Context(), project, folder.ID)
		}
	}

	if data.Perms.CanCreateShares {
		data.ShareGroups = s.shareGroups(r)
		data.ShareRoles, err = s.deps.AuthorizationRepo.ListRoles(r.Context(), "share")
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}
	if data.Perms.CanManageMembers {
		data.ProjectRoles, err = s.deps.AuthorizationRepo.ListRoles(r.Context(), "project")
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}

	s.render(w, r, "page-folder", data)
}

// watchedFolders is nil if watching is not available, which hides it.
func (s *Server) watchedFolders(r *http.Request, user *model.User) map[uuid.UUID]bool {
	watched, err := s.deps.FolderWatches.Watched(r.Context(), user.ID)
	if err != nil {
		s.deps.Logger.Warn("failed to list watched folders", "error", err)
		return nil
	}
	return watched
}

func (s *Server) resolveFolder(r *http.Request, projectID, userID uuid.UUID) (*model.Folder, error) {
	raw := chi.URLParam(r, "folderID")
	if raw == "" {
		return s.deps.Tree.GetRootFolder(r.Context(), projectID, userID)
	}

	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, errNotFound
	}

	folder, err := s.deps.Tree.GetProjectFolder(r.Context(), id, projectID)
	if err != nil {
		return nil, err
	}

	if folder == nil {
		return nil, errNotFound
	}

	return folder, nil
}

func (s *Server) breadcrumbs(r *http.Request, viewer listing.Viewer, project *model.Project, folder *model.Folder) ([]crumb, uuid.UUID, error) {
	base := "/p/" + project.Slug
	crumbs := []crumb{{Name: project.Name, URL: base}}

	if folder.ParentID == nil {
		crumbs[0].Last = true
		return crumbs, folder.ID, nil
	}

	// GetAncestorDetails returns strict ancestors with their names in one
	// query. The current folder is not included, so it is appended below.
	ancestors, err := s.deps.Tree.GetAncestorDetails(r.Context(), project.ID, folder.Path)
	if err != nil {
		return nil, uuid.Nil, err
	}

	var rootID uuid.UUID
	for _, f := range ancestors {
		// Skip the root folder; the project name already stands for it.
		if f != nil && f.ParentID == nil {
			rootID = f.ID
		}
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

	return crumbs, rootID, nil
}

type trashEntry struct {
	ID           uuid.UUID
	Name         string
	IsFolder     bool
	Kind         string
	Size         int64
	OriginalPath string
	// Folder is where the entry lived. Empty means the top of the project.
	Folder        string
	DeletedByName string
	DeletedAt     time.Time
}

const trashPageSize = 500

type trashView struct {
	ProjectView
	Entries []trashEntry
	Page    pageNav
	// RetentionDays is how long an entry stays restorable. 0 means the trash
	// is kept until someone empties it.
	RetentionDays int
}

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

	total, err := s.deps.Tree.CountTrash(r.Context(), project.ID)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	// Deleting everything on the last page reloads a page that is gone.
	page := min(pageNumber(r), max(1, (total+trashPageSize-1)/trashPageSize))
	rows, err := s.deps.Tree.ListTrash(r.Context(), project.ID, trashPageSize, (page-1)*trashPageSize)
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
			Folder:       strings.TrimPrefix(path.Dir(row.OriginalPath), "/"),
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
		Page:          makePageNav(r, page, total, trashPageSize),
		RetentionDays: s.deps.Settings.Get().TrashRetentionDays,
	}

	s.render(w, r, "page-trash", data)
}

type sharedEntry struct {
	listing.Entry
	RoleName    string
	ProjectName string
	FolderPath  string
}

type sharedView struct {
	View
	Entries  []sharedEntry
	Page     pageNav
	CanWatch bool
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
	principal := authorization.PrincipalFromUser(user)
	viewer := listing.Viewer{Surface: listing.Shared}
	watched := s.watchedFolders(r, user)
	for _, sf := range folders {
		resource := authorization.FolderResource(sf.ProjectID, sf.Folder.ID)
		access, err := s.deps.Authorizer.ReadSharedFolder(r.Context(), principal, resource)
		if err != nil && !authorization.IsDenied(err) {
			s.handleError(w, r, err)
			return
		}
		viewer.Capabilities.CanDownload = access.Capabilities.CanDownload
		viewer.Watched = nil
		if err == nil {
			viewer.Watched = watched
		}
		entries = append(entries, sharedEntry{
			Entry: viewer.Folder(sf.Folder), RoleName: sf.RoleName,
			ProjectName: sf.ProjectName, FolderPath: sf.Folder.Path,
		})
	}
	for _, sf := range files {
		resource := authorization.FileResource(sf.ProjectID, sf.File.ID)
		_, err := s.deps.Authorizer.RequireShared(r.Context(), principal, resource, authorization.ActionFileDownload, authorization.ActionFileRead)
		if err != nil && !authorization.IsDenied(err) {
			s.handleError(w, r, err)
			return
		}
		viewer.Capabilities.CanDownload = err == nil
		entries = append(entries, sharedEntry{
			Entry: viewer.File(sf.File), RoleName: sf.RoleName,
			ProjectName: sf.ProjectName, FolderPath: sf.FolderPath,
		})
	}
	slices.SortStableFunc(entries, func(a, b sharedEntry) int { return listing.Compare(a.Entry, b.Entry) })

	data := sharedView{
		View:     s.page(r, "Shared with me", "shared"),
		Page:     makePageNav(r, page, folderCount+fileCount, pageSize),
		Entries:  entries,
		CanWatch: watched != nil,
	}

	s.render(w, r, "page-shared", data)
}

type tokensView struct {
	View
	ServiceAccount *model.User
	AgentAccess    bool
	// Apps and AgentURL are for people only: a service account cannot approve.
	Apps     []model.ConnectedApp
	AgentURL string
	Tokens   []model.PersonalAccessToken
	Page     pageNav
}

func (s *Server) TokensPage(w http.ResponseWriter, r *http.Request) {
	s.renderTokens(w, r, middleware.User(r.Context()))
}

func (s *Server) ServiceTokensPage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.NotFoundPage(w, r)
		return
	}
	account, err := s.deps.UserRepo.GetByID(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if account == nil || !account.IsServiceAccount {
		s.NotFoundPage(w, r)
		return
	}
	s.renderTokens(w, r, account)
}

func (s *Server) renderTokens(w http.ResponseWriter, r *http.Request, user *model.User) {
	page := pageNumber(r)
	tokens, total, err := s.deps.PATRepo.ListByUser(r.Context(), user.ID, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := tokensView{
		AgentAccess: s.deps.AgentAccess,

		Tokens: derefAll(tokens),
		Page:   makePageNav(r, page, total, pageSize),
	}

	if user.IsServiceAccount {
		data.ServiceAccount = user
		data.View = s.page(r, user.Name+" tokens", "admin.service-accounts")
	} else {
		data.View = s.page(r, "Access tokens", "tokens")
		if s.deps.AgentAccess {
			apps, err := s.deps.AppRepo.ListByUser(r.Context(), user.ID)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			data.Apps, data.AgentURL = derefAll(apps), s.deps.BaseURLs.For(r)+middleware.MCPPath
		}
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
