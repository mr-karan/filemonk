package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

type adminUserRow struct {
	*model.User
	repository.UserStorageStats
	Groups []model.Group
}

// GroupIDs is never nil, so the page script always receives a list.
func (row adminUserRow) GroupIDs() []uuid.UUID {
	ids := make([]uuid.UUID, len(row.Groups))
	for i, group := range row.Groups {
		ids[i] = group.ID
	}
	return ids
}

type statusTab struct {
	Status model.AccountStatus
	Label  string
	Count  int
	URL    string
}

type adminUsersView struct {
	View
	Status         model.AccountStatus
	Kind           model.AccountKind
	Tabs           []statusTab
	AllGroups      []*model.Group
	Users          []adminUserRow
	Total          int
	Query          string
	Page           pageNav
	MailConfigured bool
	InviteURL      string
}

func (s *Server) AdminUsersPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	filter := repository.UserFilter{Search: query}
	if status := model.AccountStatus(r.URL.Query().Get("status")); status.Valid() {
		filter.Status = status
	}
	if kind := model.AccountKind(r.URL.Query().Get("type")); kind.Valid() {
		filter.Kind = kind
	}

	page := pageNumber(r)
	users, total, err := s.deps.UserRepo.ListUsers(r.Context(), filter, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	ids := make([]uuid.UUID, len(users))
	for i, user := range users {
		ids[i] = user.ID
	}
	stats, err := s.deps.UserRepo.StorageStats(r.Context(), ids)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	groups, err := s.deps.GroupRepo.ListForUsers(r.Context(), ids)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	rows := make([]adminUserRow, len(users))
	for i, user := range users {
		rows[i] = adminUserRow{User: user, UserStorageStats: stats[user.ID], Groups: groups[user.ID]}
	}
	allGroups, err := s.allGroups(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	counts, err := s.deps.UserRepo.CountByStatus(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminUsersView{
		View:           s.page(r, "Users", "admin.users"),
		Status:         filter.Status,
		Kind:           filter.Kind,
		Tabs:           statusTabs(counts, filter.Status),
		AllGroups:      allGroups,
		Users:          rows,
		Total:          total,
		Query:          query,
		Page:           makePageNav(r, page, total, pageSize),
		MailConfigured: s.deps.Mail != nil && s.deps.Mail.Configured(r.Context()),
		InviteURL:      strings.TrimRight(s.deps.BaseURL, "/") + "/invite",
	}

	s.render(w, r, "page-admin-users", data)
}

// statusTabs leaves out the approval tab when nobody is waiting, because most
// instances never use it.
func statusTabs(counts map[model.AccountStatus]int, current model.AccountStatus) []statusTab {
	all := 0
	for _, count := range counts {
		all += count
	}
	tabs := []statusTab{{Label: "All", Count: all, URL: "/admin/users"}}
	for _, tab := range []statusTab{
		{Status: model.AccountPending, Label: "Waiting for approval"},
		{Status: model.AccountActive, Label: "Active"},
		{Status: model.AccountInvited, Label: "Invited"},
		{Status: model.AccountDeactivated, Label: "Deactivated"},
	} {
		tab.Count = counts[tab.Status]
		if tab.Status == model.AccountPending && tab.Count == 0 && current != tab.Status {
			continue
		}
		tab.URL = "/admin/users?status=" + string(tab.Status)
		tabs = append(tabs, tab)
	}
	return tabs
}

type inviteView struct {
	View
	IsReset bool
}

func (s *Server) ResetPage(w http.ResponseWriter, r *http.Request) {
	if !s.deps.PasswordLogin.IsEnabled() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "page-invite", inviteView{
		View:    s.page(r, "Reset your password", "invite"),
		IsReset: true,
	})
}

// InvitePage renders a form whose invitation links carry credentials in the fragment to keep them out of access logs.
func (s *Server) InvitePage(w http.ResponseWriter, r *http.Request) {
	if !s.deps.PasswordLogin.IsEnabled() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "page-invite", inviteView{
		View:    s.page(r, "Join FileMonk", "invite"),
		IsReset: false,
	})
}

type adminProjectRow struct {
	model.Project
	OwnerName   string
	OwnerEmail  string
	TeamName    string
	FileCount   int
	StorageUsed int64
	// EffectiveQuota is the quota actually in force, which may come from a
	// team rather than the project. Shown because a project with no override
	// of its own is not necessarily unlimited, and an administrator reading
	// "no quota" off this page would be wrong about that.
	EffectiveQuota *int64
	QuotaFromTeam  bool
}

func (row adminProjectRow) InheritedQuota() bool {
	return row.StorageQuotaBytes == nil && row.EffectiveQuota != nil
}

// PercentUsed is how full the project is against the quota in force, uncapped
// so an over-quota project (quota lowered after upload) reads as what it is.
// Zero when no quota applies.
func (row adminProjectRow) PercentUsed() int {
	if row.EffectiveQuota == nil || *row.EffectiveQuota <= 0 {
		return 0
	}
	return int(row.StorageUsed * 100 / *row.EffectiveQuota)
}

// QuotaHuman renders the quota in force for the listing; FormatBytes takes a
// value, and templates cannot dereference the pointer themselves.
func (row adminProjectRow) QuotaHuman() string {
	if row.EffectiveQuota == nil {
		return ""
	}
	return FormatBytes(*row.EffectiveQuota)
}

func (row adminProjectRow) fraction() float64 {
	if row.EffectiveQuota == nil || *row.EffectiveQuota <= 0 {
		return -1
	}
	return float64(row.StorageUsed) / float64(*row.EffectiveQuota)
}

type adminProjectsView struct {
	View
	Rows  []adminProjectRow
	Total int
	Query string
	Teams []model.Group
	Page  pageNav
}

// AdminProjectsPage lists every project with its storage usage and quota,
// fullest first, so an administrator can see who is close to full.
func (s *Server) AdminProjectsPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	projects, err := s.allProjects(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	ownerIDs := make([]uuid.UUID, 0, len(projects))
	seenOwners := make(map[uuid.UUID]struct{}, len(projects))
	for _, p := range projects {
		if _, ok := seenOwners[p.OwnerID]; !ok {
			seenOwners[p.OwnerID] = struct{}{}
			ownerIDs = append(ownerIDs, p.OwnerID)
		}
	}

	owners, err := s.deps.UserRepo.GetByIDs(r.Context(), ownerIDs)
	if err != nil {
		s.deps.Logger.Warn("failed to load project owners", "error", err)
		owners = map[uuid.UUID]*model.User{}
	}

	teams, err := s.allGroups(r.Context())
	if err != nil {
		s.deps.Logger.Warn("failed to load teams", "error", err)
	}
	teamNames := make(map[uuid.UUID]string, len(teams))
	for _, t := range teams {
		teamNames[t.ID] = t.Name
	}

	rows := make([]adminProjectRow, 0, len(projects))
	ids := make([]uuid.UUID, 0, len(projects))
	for _, p := range projects {
		row := adminProjectRow{Project: p}
		if owner := owners[p.OwnerID]; owner != nil {
			row.OwnerName = owner.Name
			row.OwnerEmail = owner.Email
		}
		if p.OwnerGroupID != nil {
			row.TeamName = teamNames[*p.OwnerGroupID]
		}

		if query != "" && !matchesProjectQuery(row, query) {
			continue
		}

		rows = append(rows, row)
		ids = append(ids, p.ID)
	}

	stats, err := s.deps.ProjectRepo.GetProjectsStats(r.Context(), ids)
	if err != nil {
		// Usage is the point of this page, but a stats failure should degrade
		// the numbers, not take down the listing.
		s.deps.Logger.Warn("failed to load project stats", "error", err)
		stats = map[uuid.UUID]repository.ProjectStats{}
	}

	limits, limitsErr := s.deps.ProjectRepo.ResolveLimitsFor(r.Context(), ids)
	if limitsErr != nil {
		s.deps.Logger.Warn("failed to resolve project limits", "error", limitsErr)
	}

	for i := range rows {
		row := &rows[i]
		if st, ok := stats[row.ID]; ok {
			row.FileCount = st.FileCount
			row.StorageUsed = st.StorageUsed
		}
		if l, ok := limits[row.ID]; ok {
			row.EffectiveQuota = l.StorageQuotaBytes
			row.QuotaFromTeam = l.QuotaFromTeam
		} else {
			row.EffectiveQuota = row.StorageQuotaBytes
		}
	}

	// Fullest first: quota'd projects by fraction used, the unlimited ones
	// after them by raw usage. The page exists to answer "who is about to
	// hit their quota", so that order is the default rather than an option.
	sort.SliceStable(rows, func(i, j int) bool {
		fi, fj := rows[i].fraction(), rows[j].fraction()
		if (fi >= 0) != (fj >= 0) {
			return fi >= 0
		}
		if fi != fj {
			return fi > fj
		}
		return rows[i].StorageUsed > rows[j].StorageUsed
	})

	page := pageNumber(r)
	offset := min((page-1)*pageSize, len(rows))
	end := min(offset+pageSize, len(rows))
	data := adminProjectsView{
		View:  s.page(r, "Projects", "admin.projects"),
		Rows:  rows[offset:end],
		Page:  makePageNav(r, page, len(rows), pageSize),
		Total: len(projects),
		Query: query,
		Teams: derefAll(teams),
	}

	s.render(w, r, "page-admin-projects", data)
}

func matchesProjectQuery(row adminProjectRow, query string) bool {
	q := strings.ToLower(query)
	for _, field := range []string{row.Name, row.Slug, row.OwnerName, row.OwnerEmail, row.TeamName} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

func (s *Server) allProjects(ctx context.Context) ([]model.Project, error) {
	const batchSize = 500

	var projects []model.Project

	for offset := 0; ; offset += batchSize {
		page, total, err := s.deps.ProjectRepo.ListAll(ctx, batchSize, offset)
		if err != nil {
			return nil, err
		}

		for _, p := range page {
			if p != nil {
				projects = append(projects, *p)
			}
		}

		if len(page) == 0 || len(projects) >= total {
			return projects, nil
		}
	}
}

type groupRow struct {
	model.Group
	Members     []model.User
	MemberCount int
}

func (g groupRow) MoreMembers() int {
	return g.MemberCount - len(g.Members)
}

type adminGroupsView struct {
	View
	Groups []groupRow
	Page   pageNav
	Total  int
	Query  string
}

func (s *Server) AdminGroupsPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	page := pageNumber(r)
	groups, total, err := s.deps.GroupRepo.List(r.Context(), query, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	groupIDs := make([]uuid.UUID, 0, len(groups))
	for _, g := range groups {
		groupIDs = append(groupIDs, g.ID)
	}
	previews, err := s.deps.GroupRepo.PreviewMembers(r.Context(), groupIDs)
	if err != nil {
		// A group whose members can't be read is still worth listing.
		s.deps.Logger.Warn("failed to list group members", "error", err)
		previews = nil
	}

	rows := make([]groupRow, 0, len(groups))
	for _, g := range groups {
		preview := previews[g.ID]
		rows = append(rows, groupRow{Group: *g, Members: preview.Members, MemberCount: preview.Count})
	}

	data := adminGroupsView{
		View:   s.page(r, "Groups", "admin.groups"),
		Groups: rows,
		Page:   makePageNav(r, page, total, pageSize),
		Total:  total,
		Query:  query,
	}

	s.render(w, r, "page-admin-groups", data)
}

type adminGroupView struct {
	View
	Group        model.Group
	Members      []model.User
	TeamProjects []repository.TeamProject
	// Limits is what this team hands down — its own values where it has them,
	// the instance settings where it does not.
	Limits       service.Limits
	AllProjects  []model.Project
	ProjectRoles []repository.RoleDefinition
}

// The source tells administrators whether a limit comes from the team or the instance.
type limitRow struct {
	Label  string
	Value  string
	Source string
}

func (v adminGroupView) EffectiveLimits() []limitRow {
	const fromTeam, fromInstance = "This team", "Instance setting"

	quota := limitRow{Label: "Storage quota", Value: "Unlimited",
		Source: fromInstance}
	if v.Group.StorageQuotaBytes != nil {
		quota.Value = FormatBytes(*v.Group.StorageQuotaBytes)
		quota.Source = fromTeam
	}

	maxFile := limitRow{Label: "Maximum file size", Value: "Unlimited", Source: fromInstance}
	if v.Limits.MaxFileSizeBytes > 0 {
		maxFile.Value = FormatBytes(v.Limits.MaxFileSizeBytes)
	}
	if v.Group.MaxFileSizeBytes != nil {
		maxFile.Source = fromTeam
	}

	ttl := limitRow{Label: "File lifetime", Value: "Unlimited", Source: fromInstance}
	if v.Limits.DefaultTTLDays > 0 {
		ttl.Value = Pluralize(v.Limits.DefaultTTLDays, "day", "days")
	}
	if v.Group.DefaultTTLDays != nil && *v.Group.DefaultTTLDays == v.Limits.DefaultTTLDays {
		ttl.Source = fromTeam
	}

	return []limitRow{quota, maxFile, ttl}
}

// OwnedCount is how many of the team's projects it is accountable for, which
// is also how many have to be transferred before it can be deleted.
func (v adminGroupView) OwnedCount() int {
	n := 0
	for _, p := range v.TeamProjects {
		if p.Owned {
			n++
		}
	}
	return n
}

func (s *Server) AdminGroupPage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.errorPage(w, r, http.StatusNotFound, "No such team", "Check the address.")
		return
	}

	group, err := s.deps.GroupRepo.GetByID(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if group == nil {
		s.errorPage(w, r, http.StatusNotFound, "No such team", "It may have been deleted.")
		return
	}

	members, err := s.deps.GroupRepo.ListMembers(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	projects, err := s.deps.TeamRepo.ListProjectsForGroup(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	all, err := s.allProjects(r.Context())
	if err != nil {
		// The picker is a convenience; the page is still worth showing without
		// it.
		s.deps.Logger.Warn("failed to list projects for the team picker", "error", err)
	}

	roles, err := s.deps.AuthorizationRepo.ListRoles(r.Context(), "project")
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminGroupView{
		View:         s.page(r, group.Name, "admin.groups"),
		Group:        *group,
		Members:      derefAll(members),
		TeamProjects: projects,
		Limits:       s.deps.Limits.ForGroup(group),
		AllProjects:  all,
		ProjectRoles: roles,
	}

	s.render(w, r, "page-admin-group", data)
}

type permissionOption struct {
	Slug        authorization.Action `json:"slug"`
	DisplayName string               `json:"display_name"`
	Description string               `json:"description"`
}

func permissionOptions(scope authorization.Scope) []permissionOption {
	definitions := authorization.Catalogue(scope)
	options := make([]permissionOption, 0, len(definitions))
	for _, definition := range definitions {
		options = append(options, permissionOption{definition.Code, definition.Name, definition.Description})
	}
	sort.Slice(options, func(i, j int) bool { return options[i].Slug < options[j].Slug })
	return options
}

// adminRolesView includes built-in roles, whose permission sets are read-only.
type adminRolesView struct {
	View
	ProjectRoles       []roleRow
	ShareRoles         []roleRow
	ProjectPermissions []permissionOption
	SharePermissions   []permissionOption
}

// AdminRolesPage lets instance administrators define reusable permission
// sets for projects and direct resource shares.
func (s *Server) AdminRolesPage(w http.ResponseWriter, r *http.Request) {
	roles, err := s.deps.AuthorizationRepo.ListRoles(r.Context(), "")
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	var projectRoles, shareRoles []repository.RoleDefinition
	for _, role := range roles {
		switch authorization.Scope(role.Scope) {
		case authorization.ScopeProject:
			projectRoles = append(projectRoles, role)
		case authorization.ScopeShare:
			shareRoles = append(shareRoles, role)
		}
	}
	projectPermissions := permissionOptions(authorization.ScopeProject)
	sharePermissions := permissionOptions(authorization.ScopeShare)
	data := adminRolesView{
		View:               s.page(r, "Roles", "admin.roles"),
		ProjectRoles:       roleRows(projectRoles, projectPermissions),
		ShareRoles:         roleRows(shareRoles, sharePermissions),
		ProjectPermissions: projectPermissions,
		SharePermissions:   sharePermissions,
	}

	s.render(w, r, "page-admin-roles", data)
}

type adminServiceAccountsView struct {
	View
	Accounts []model.User
	Total    int
	Page     pageNav
}

// AdminServiceAccountsPage lists non-human accounts used by automation.
func (s *Server) AdminServiceAccountsPage(w http.ResponseWriter, r *http.Request) {
	page := pageNumber(r)
	accounts, total, err := s.deps.UserRepo.ListServiceAccounts(r.Context(), pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminServiceAccountsView{
		View:     s.page(r, "Service accounts", "admin.service-accounts"),
		Accounts: derefAll(accounts),
		Total:    total,
		Page:     makePageNav(r, page, total, pageSize),
	}

	s.render(w, r, "page-admin-service-accounts", data)
}

type adminStatusView struct {
	View
	Status service.Status
}

// AdminStatusPage shows whether the instance works and what it stores.
func (s *Server) AdminStatusPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "page-admin-status", adminStatusView{
		View:   s.page(r, "Status", "admin.status"),
		Status: s.deps.Status.Status(r.Context()),
	})
}

type adminJobsView struct {
	View
	Jobs                 []model.JobStatus
	FileTTLBackfillJobID string
}

// AdminJobsPage shows the scheduled maintenance jobs and their health.
func (s *Server) AdminJobsPage(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.JobRunner.ListJobs(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminJobsView{
		View:                 s.page(r, "Background jobs", "admin.jobs"),
		Jobs:                 list,
		FileTTLBackfillJobID: repository.FileTTLBackfillJobID,
	}

	s.render(w, r, "page-admin-jobs", data)
}

type adminSettingsView struct {
	View
	FileTTLImpact       []repository.FileTTLImpact
	FileTTLPreviewError bool
	Settings            service.Settings
	RegistrationEnabled bool
	OIDCProviders       []auth.ProviderInfo
	AdminHasIdentity    bool
}

func (s *Server) AdminSettingsFilesPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Files", "admin.settings.files", "page-settings-files")
}

func (s *Server) AdminSettingsSharingPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Sharing", "admin.settings.sharing", "page-settings-sharing")
}

func (s *Server) AdminSettingsAccountsPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Accounts", "admin.settings.accounts", "page-settings-accounts")
}

// renderSettings renders one settings page. Every one of them carries the whole
// Settings value whether or not it shows all of it: the pages that save send
// only their own fields, and the page needs the rest to tell the user how the
// parts interact — the file lifetime hint has to know the trash window.
func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, title, pageID, tpl string) {
	view := s.page(r, title, pageID)
	data := adminSettingsView{
		View:                view,
		Settings:            s.deps.Settings.Get(),
		RegistrationEnabled: s.deps.RegistrationEnabled,
		OIDCProviders:       s.deps.OIDCProviders,
		AdminHasIdentity:    view.User != nil && auth.UsableIdentity(view.User.OIDCIssuer, s.deps.OIDCProviders),
	}

	if pageID == "admin.settings.files" && data.Settings.FileTTLCap(true) > 0 {
		impact, err := s.deps.FileTTLBackfill.Preview(r.Context(), data.Settings.MaxTTLDays, data.Settings.FileTTLCap(true))
		if err != nil {
			s.deps.Logger.ErrorContext(r.Context(), "failed to preview file lifetime update", "error", err)
			data.FileTTLPreviewError = true
		}
		data.FileTTLImpact = impact
	}

	s.render(w, r, tpl, data)
}

type adminAuditView struct {
	View
	AuditTable auditTable
	Total      int
	// Filters carries the current query back to the form so it survives
	// paging, and into the export link so a download matches what is on
	// screen.
	Filters auditFilters
	Actions []string
	// FilterActors and FilterProjects populate the pickers, drawn from the
	// entries themselves rather than from the user and project tables: an
	// audit search is usually about someone or something that has since been
	// deleted.
	FilterActors   []string
	FilterProjects []string
	Page           pageNav
	// template.URL, not string: in a href="?..." context html/template
	// re-escapes a plain string's '=' and '&', so the server received one
	// mangled key instead of the filters and the export quietly ignored them.
	// url.Values.Encode() output is already correctly encoded.
	Query template.URL
}

// Dates are held as the strings the date inputs produce, so the form and the
// export link repeat exactly what was asked for.
type auditFilters struct {
	Action   string
	Actor    string
	Project  string
	Resource string
	Search   string
	From     string
	To       string
}

// auditActions are the event families the filter offers. Actions are named
// "<subject>.<verb>", so filtering by prefix groups them naturally.
var auditActions = model.AuditFamilies()

func (s *Server) AdminAuditPage(w http.ResponseWriter, r *http.Request) {
	const perPage = 100

	page := pageNumber(r)

	filters := auditFiltersFrom(r)

	query, err := auditQuery(filters)
	if err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Invalid audit filters", err.Error())
		return
	}
	query.Limit = perPage
	query.Offset = (page - 1) * perPage

	entries, total, err := s.deps.AuditRepo.List(r.Context(), query)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	actors, projects, err := s.auditLabels.distinctLabels(r.Context())
	if err != nil {
		// The pickers are a convenience; losing them should not lose the page.
		s.deps.Logger.Warn("could not load audit filter options", "error", err)
	}

	pageLink := makePageNav(r, page, total, perPage)
	pageLink.PreviousLabel, pageLink.NextLabel = "Newer", "Older"
	data := adminAuditView{
		View:           s.page(r, "Audit log", "admin.audit"),
		AuditTable:     makeAuditTable(entries, true, true, "audit-row"),
		Total:          total,
		Filters:        filters,
		Actions:        auditActions,
		FilterActors:   actors,
		FilterProjects: projects,
		Page:           pageLink,
		Query:          template.URL(filters.encode()),
	}

	s.render(w, r, "page-admin-audit", data)
}

func auditFiltersFrom(r *http.Request) auditFilters {
	q := r.URL.Query()
	return auditFilters{
		Action:   strings.TrimSpace(q.Get("action")),
		Actor:    strings.TrimSpace(q.Get("actor")),
		Project:  strings.TrimSpace(q.Get("project")),
		Resource: strings.TrimSpace(q.Get("resource")),
		Search:   strings.TrimSpace(q.Get("q")),
		From:     strings.TrimSpace(q.Get("from")),
		To:       strings.TrimSpace(q.Get("to")),
	}
}

func (f auditFilters) encode() string {
	v := url.Values{}
	for key, value := range map[string]string{
		"action": f.Action, "actor": f.Actor, "project": f.Project,
		"resource": f.Resource, "q": f.Search, "from": f.From, "to": f.To,
	} {
		if value != "" {
			v.Set(key, value)
		}
	}
	return v.Encode()
}

// The actor and project filters match the labels stored on the row rather than
// joining to the users and projects tables, because an audit search is most
// often about an account or a project that no longer exists — which is the
// case a join would silently drop.
func auditQuery(f auditFilters) (repository.AuditQuery, error) {
	q := repository.AuditQuery{
		Action: f.Action,
		Search: f.Search,
	}

	if f.Resource != "" {
		resource := f.Resource
		q.ResourceType = &resource
	}

	// The date inputs give a day; the range runs from the start of "from" to
	// the start of the day after "to", so a single day selects that whole day
	// rather than nothing.
	if f.From != "" {
		start, err := time.Parse(time.DateOnly, f.From)
		if err != nil {
			return q, errors.New("from must be a date in YYYY-MM-DD format")
		}
		q.From = &start
	}
	if f.To != "" {
		day, err := time.Parse(time.DateOnly, f.To)
		if err != nil {
			return q, errors.New("to must be a date in YYYY-MM-DD format")
		}
		end := day.AddDate(0, 0, 1)
		q.To = &end
	}

	q.ActorLabel = f.Actor
	q.ProjectLabel = f.Project

	return q, nil
}

// AdminAuditExport honours the listing filters and ignores pagination.
func (s *Server) AdminAuditExport(w http.ResponseWriter, r *http.Request) {
	filters := auditFiltersFrom(r)

	query, err := auditQuery(filters)
	if err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "Invalid audit filters", err.Error())
		return
	}
	query.Limit = repository.AuditMaxLimit
	query.Offset = 0
	// Keep the count for the export so the truncation marker is exact. A
	// result with exactly AuditMaxLimit rows is not necessarily truncated.
	query.SkipCount = false

	entries, total, err := s.deps.AuditRepo.List(r.Context(), query)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="filemonk-audit.csv"`)

	cw := csv.NewWriter(w)

	header := []string{"time", "action", "actor", "project", "resource_type", "resource_id", "ip_address", "user_agent", "metadata", "resource_name", "resource_path", "via"}
	if err := cw.Write(header); err != nil {
		s.deps.Logger.Warn("audit export failed", "error", err)
		return
	}

	written := 0
	for _, e := range entries {
		name, resourcePath := auditResource(e)
		resourceID := ""
		if e.ResourceID != nil {
			resourceID = e.ResourceID.String()
		}

		metadata := ""
		if len(e.Metadata) > 0 {
			if raw, err := json.Marshal(e.Metadata); err == nil {
				metadata = string(raw)
			}
		}

		row := []string{
			csvCell(e.CreatedAt.UTC().Format(time.RFC3339)),
			csvCell(e.Action),
			csvCell(e.ActorLabel),
			csvCell(e.ProjectLabel),
			csvCell(e.ResourceType),
			csvCell(resourceID),
			csvCell(e.IPAddress),
			csvCell(e.UserAgent),
			csvCell(metadata),
			csvCell(name),
			csvCell(resourcePath),
			csvCell(auditVia(e.Metadata)),
		}
		if err := cw.Write(row); err != nil {
			// The response is already streaming, so there is nothing to say to
			// the client beyond a truncated file. Say it here instead.
			s.deps.Logger.Warn("audit export truncated", "error", err, "written", written)
			return
		}
		written++
	}

	if total > len(entries) {
		warning := fmt.Sprintf("# WARNING: audit export truncated after %d of %d matching rows; narrow the filters to export the remaining records", len(entries), total)
		if err := cw.Write([]string{warning}); err != nil {
			s.deps.Logger.Warn("audit export truncation marker failed", "error", err, "written", written)
			return
		}
		s.deps.Logger.Warn("audit export hit its row cap",
			"exported", len(entries), "cap", repository.AuditMaxLimit)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		s.deps.Logger.Warn("audit export truncated", "error", err, "written", written)
	}
}

// csvCell stops spreadsheet programs from interpreting exported values as
// formulas. Ordinary readers display a leading apostrophe as part of the value.
// Spreadsheet programs use it to treat the cell as text.
func csvCell(value string) string {
	trimmed := strings.TrimLeft(value, "\t\r\n ")
	if trimmed == "" {
		return value
	}
	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + value
	default:
		return value
	}
}
