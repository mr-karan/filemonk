package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

type adminUsersView struct {
	View
	Users []model.User
	Total int
	Query string
	Page  pageNav
}

// AdminUsersPage lists every account on the instance.
func (s *Server) AdminUsersPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	page := pageNumber(r)
	users, total, err := s.userRepo.ListUsers(r.Context(), query, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminUsersView{
		View:  s.view(w, r, "Users", "admin.users"),
		Users: derefAll(users),
		Total: total,
		Query: query,
		Page:  makePageNav(r, page, total),
	}

	s.render(w, r, "page-admin-users", data)
}

// inviteView tells the one template which of the two it is rendering. The form
// is identical — spend a token, choose a password — and only the wording
// differs, so a second template would be a copy that drifts.
type inviteView struct {
	View
	IsReset bool
}

// ResetPage is the invitation form, reached from a password-reset link.
func (s *Server) ResetPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "page-invite", inviteView{
		View:    NewView("Reset your password", "invite", nil),
		IsReset: true,
	})
}

// InvitePage renders the form where an invited person redeems their token and
// sets a password. Unauthenticated by necessity — the visitor has no way in
// yet. The token is never carried in the URL, where it would end up in access
// logs and browser history; the person pastes it into the form instead.
func (s *Server) InvitePage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "page-invite", inviteView{
		View:    NewView("Join FileMonk", "invite", nil),
		IsReset: false,
	})
}

// ---------------------------------------------------------------------------
// Projects (storage oversight)
// ---------------------------------------------------------------------------

// adminProjectRow is one project with its owner, team and usage rolled in.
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
}

// InheritedQuota reports whether the quota in force comes from a team rather
// than from the project's own override.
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

// fraction orders rows by fullness; -1 marks "no quota" so those sort last.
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
	// Teams populates the owning-team picker.
	Teams []model.Group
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

	ids := make([]uuid.UUID, 0, len(projects))
	ownerIDs := make([]uuid.UUID, 0, len(projects))
	seenOwners := make(map[uuid.UUID]struct{}, len(projects))
	for _, p := range projects {
		ids = append(ids, p.ID)
		if _, ok := seenOwners[p.OwnerID]; !ok {
			seenOwners[p.OwnerID] = struct{}{}
			ownerIDs = append(ownerIDs, p.OwnerID)
		}
	}

	stats, err := s.projectRepo.GetProjectsStats(r.Context(), ids)
	if err != nil {
		// Usage is the point of this page, but a stats failure should degrade
		// the numbers, not take down the listing.
		s.logger.Warn("failed to load project stats", "error", err)
		stats = map[uuid.UUID]repository.ProjectStats{}
	}

	owners, err := s.userRepo.GetByIDs(r.Context(), ownerIDs)
	if err != nil {
		s.logger.Warn("failed to load project owners", "error", err)
		owners = map[uuid.UUID]*model.User{}
	}

	teams, _, err := s.groupRepo.List(r.Context(), "", 200, 0)
	if err != nil {
		s.logger.Warn("failed to load teams", "error", err)
	}
	teamNames := make(map[uuid.UUID]string, len(teams))
	for _, t := range teams {
		teamNames[t.ID] = t.Name
	}

	// Resolved for the whole page in one query, reusing the ids already
	// gathered for the stats. Per project this was a query per row, on top of
	// the fan-out that collected the projects.
	limits, limitsErr := s.projectRepo.ResolveLimitsFor(r.Context(), ids)
	if limitsErr != nil {
		s.logger.Warn("failed to resolve project limits", "error", limitsErr)
	}

	rows := make([]adminProjectRow, 0, len(projects))
	for _, p := range projects {
		row := adminProjectRow{Project: p}
		if st, ok := stats[p.ID]; ok {
			row.FileCount = st.FileCount
			row.StorageUsed = st.StorageUsed
		}
		if owner := owners[p.OwnerID]; owner != nil {
			row.OwnerName = owner.Name
			row.OwnerEmail = owner.Email
		}
		if p.OwnerGroupID != nil {
			row.TeamName = teamNames[*p.OwnerGroupID]
		}

		// The quota in force, which may come from a team rather than the row:
		// this page exists to show who is close to full.
		if l, ok := limits[p.ID]; ok {
			row.EffectiveQuota = l.StorageQuotaBytes
		} else {
			row.EffectiveQuota = p.StorageQuotaBytes
		}

		if query != "" && !matchesProjectQuery(row, query) {
			continue
		}

		rows = append(rows, row)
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

	data := adminProjectsView{
		View:  s.view(w, r, "Projects", "admin.projects"),
		Rows:  rows,
		Total: len(projects),
		Query: query,
		Teams: derefAll(teams),
	}

	s.render(w, r, "page-admin-projects", data)
}

// matchesProjectQuery filters the project listing by name, slug, owner or team.
func matchesProjectQuery(row adminProjectRow, query string) bool {
	q := strings.ToLower(query)
	for _, field := range []string{row.Name, row.Slug, row.OwnerName, row.OwnerEmail, row.TeamName} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

// allProjects returns every project on the instance.
func (s *Server) allProjects(ctx context.Context) ([]model.Project, error) {
	const pageSize = 500

	var projects []model.Project

	for offset := 0; ; offset += pageSize {
		page, total, err := s.projectRepo.ListAll(ctx, pageSize, offset)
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

// ---------------------------------------------------------------------------
// Groups
// ---------------------------------------------------------------------------

// groupRow is a group plus its member count, which the list needs and the
// repository doesn't return.
type groupRow struct {
	model.Group
	Members []model.User
}

type adminGroupsView struct {
	View
	Groups []groupRow
	Total  int
	Query  string
}

// AdminGroupsPage lists groups and their members.
func (s *Server) AdminGroupsPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	groups, total, err := s.groupRepo.List(r.Context(), query, 200, 0)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	groupIDs := make([]uuid.UUID, 0, len(groups))
	for _, g := range groups {
		groupIDs = append(groupIDs, g.ID)
	}
	membersByGroup, err := s.groupRepo.ListMembersForGroups(r.Context(), groupIDs)
	if err != nil {
		// A group whose members can't be read is still worth listing.
		s.logger.Warn("failed to list group members", "error", err)
		membersByGroup = nil
	}

	rows := make([]groupRow, 0, len(groups))
	for _, g := range groups {
		rows = append(rows, groupRow{Group: *g, Members: derefAll(membersByGroup[g.ID])})
	}

	data := adminGroupsView{
		View:   s.view(w, r, "Groups", "admin.groups"),
		Groups: rows,
		Total:  total,
		Query:  query,
	}

	s.render(w, r, "page-admin-groups", data)
}

// adminGroupView is one team in full: who is in it, what it can reach, and
// what its projects inherit from it.
type adminGroupView struct {
	View
	Group   model.Group
	Members []model.User
	// TeamProjects, not Projects: an embedded View already has a Projects
	// field holding the sidebar's list, and a same-named field here shadows
	// it — the sidebar then tries to render these as project links and the
	// whole page 500s. The audit view carries the same scar.
	TeamProjects []repository.TeamProject
	// Limits is what this team hands down — its own values where it has them,
	// the instance settings where it does not.
	Limits service.Limits
	// AllProjects populates the project picker. Members are searched on demand.
	AllProjects []model.Project
	// ProjectRoles is read from the normalized role catalogue for team grants.
	ProjectRoles []repository.RoleDefinition
}

// limitRow is one limit as the team page shows it: what applies, and which
// tier said so. The source matters more than the number — an administrator
// looking at a team's page needs to know whether they are reading this team's
// decision or the instance's.
type limitRow struct {
	Label  string
	Value  string
	Source string
}

// EffectiveLimits describes what this team hands down.
func (v adminGroupView) EffectiveLimits() []limitRow {
	const fromTeam, fromInstance = "Set on this team", "Instance setting"

	quota := limitRow{Label: "Storage quota", Value: "Unlimited",
		Source: "No team limit, and the instance has no default"}
	if v.Group.StorageQuotaBytes != nil {
		quota.Value = FormatBytes(*v.Group.StorageQuotaBytes)
		quota.Source = fromTeam
	}

	maxFile := limitRow{Label: "Largest single upload", Value: "Unlimited", Source: fromInstance}
	if v.Limits.MaxFileSizeBytes > 0 {
		maxFile.Value = FormatBytes(v.Limits.MaxFileSizeBytes)
	}
	if v.Group.MaxFileSizeBytes != nil {
		maxFile.Source = fromTeam
	}

	ttl := limitRow{Label: "Retention", Value: "Kept indefinitely", Source: fromInstance}
	if v.Limits.DefaultTTLDays > 0 {
		ttl.Value = Pluralize(v.Limits.DefaultTTLDays, "day", "days")
	}
	if v.Group.DefaultTTLDays != nil {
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

// AdminGroupPage shows one team: members, projects and effective limits.
func (s *Server) AdminGroupPage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.errorPage(w, r, http.StatusNotFound, "No such team", "That team ID is not valid.")
		return
	}

	group, err := s.groupRepo.GetByID(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if group == nil {
		s.errorPage(w, r, http.StatusNotFound, "No such team", "This team has been deleted, or never existed.")
		return
	}

	members, err := s.groupRepo.ListMembers(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	projects, err := s.teamRepo.ListProjectsForGroup(r.Context(), id)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	all, err := s.allProjects(r.Context())
	if err != nil {
		// The picker is a convenience; the page is still worth showing without
		// it.
		s.logger.Warn("failed to list projects for the team picker", "error", err)
	}

	data := adminGroupView{
		View:         s.view(w, r, group.Name, "admin.groups"),
		Group:        *group,
		Members:      derefAll(members),
		TeamProjects: projects,
		Limits:       s.limits.ForGroup(group),
		AllProjects:  all,
		ProjectRoles: s.roleOptions(r.Context(), "project"),
	}

	s.render(w, r, "page-admin-group", data)
}

// ---------------------------------------------------------------------------
// Roles
// ---------------------------------------------------------------------------

// adminRolesView carries the full normalized catalogue. Built-in roles appear
// alongside custom roles, but the client leaves them read-only because their
// permission sets are part of the product contract.
type adminRolesView struct {
	View
	ProjectRoles       []repository.RoleDefinition
	ShareRoles         []repository.RoleDefinition
	ProjectPermissions []repository.PermissionDefinition
	SharePermissions   []repository.PermissionDefinition
}

// AdminRolesPage lets instance administrators define reusable permission
// sets for projects and direct resource shares.
func (s *Server) AdminRolesPage(w http.ResponseWriter, r *http.Request) {
	data := adminRolesView{
		View:         s.view(w, r, "Roles", "admin.roles"),
		ProjectRoles: s.roleOptions(r.Context(), "project"),
		ShareRoles:   s.roleOptions(r.Context(), "share"),
	}

	if s.authorizationRepo != nil {
		var err error
		data.ProjectPermissions, err = s.authorizationRepo.ListPermissions(r.Context(), "project")
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		data.SharePermissions, err = s.authorizationRepo.ListPermissions(r.Context(), "share")
		if err != nil {
			s.handleError(w, r, err)
			return
		}
	}

	s.render(w, r, "page-admin-roles", data)
}

// ---------------------------------------------------------------------------
// Service accounts
// ---------------------------------------------------------------------------

type adminServiceAccountsView struct {
	View
	Accounts []model.User
	Total    int
	Page     pageNav
}

// AdminServiceAccountsPage lists non-human accounts used by automation.
func (s *Server) AdminServiceAccountsPage(w http.ResponseWriter, r *http.Request) {
	page := pageNumber(r)
	accounts, total, err := s.userRepo.ListServiceAccounts(r.Context(), pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	data := adminServiceAccountsView{
		View:     s.view(w, r, "Service accounts", "admin.service-accounts"),
		Accounts: derefAll(accounts),
		Total:    total,
		Page:     makePageNav(r, page, total),
	}

	s.render(w, r, "page-admin-service-accounts", data)
}

// ---------------------------------------------------------------------------
// Background jobs
// ---------------------------------------------------------------------------

type adminJobsView struct {
	View
	Jobs []jobs.JobStatus
}

// AdminJobsPage shows the scheduled maintenance jobs and their health.
func (s *Server) AdminJobsPage(w http.ResponseWriter, r *http.Request) {
	list, err := s.jobRunner.ListJobs(r.Context())
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	for i := range list {
		list[i].ScheduleHuman = jobs.DescribeCronSchedule(list[i].Schedule)
	}

	data := adminJobsView{
		View: s.view(w, r, "Background jobs", "admin.jobs"),
		Jobs: list,
	}

	s.render(w, r, "page-admin-jobs", data)
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

type adminSettingsView struct {
	View
	Settings service.Settings
}

// The settings pages. One subject each, so the save action on a page covers
// everything on it — which the single scrolling page could not claim, since its
// save bar governed three sections out of six.
//
// They differ only in title and template, but they are written out rather than
// generated from a table: a route list you can read is worth more than four
// saved lines, and the compiler checks these.

func (s *Server) AdminSettingsFilesPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Files", "admin.settings.files", "page-settings-files")
}

func (s *Server) AdminSettingsSharingPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Sharing", "admin.settings.sharing", "page-settings-sharing")
}

func (s *Server) AdminSettingsAccountsPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Accounts", "admin.settings.accounts", "page-settings-accounts")
}

func (s *Server) AdminSettingsStoragePage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Storage", "admin.settings.storage", "page-settings-storage")
}

func (s *Server) AdminSettingsMailPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "Mail", "admin.settings.mail", "page-settings-mail")
}

func (s *Server) AdminSettingsSystemPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, "System", "admin.settings.system", "page-settings-system")
}

// renderSettings renders one settings page. Every one of them carries the whole
// Settings value whether or not it shows all of it: the pages that save send
// only their own fields, and the page needs the rest to tell the user how the
// parts interact — the file lifetime hint has to know the trash window.
func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, title, pageID, tpl string) {
	data := adminSettingsView{
		View:     s.view(w, r, title, pageID),
		Settings: s.settings.Get(),
	}

	s.render(w, r, tpl, data)
}

// ---------------------------------------------------------------------------
// Audit log
// ---------------------------------------------------------------------------

type adminAuditView struct {
	View
	Entries []model.AuditLog
	Total   int
	// Filters carries the current query back to the form so it survives
	// paging, and into the export link so a download matches what is on
	// screen.
	Filters auditFilters
	// Actions offers the action prefixes worth filtering by.
	Actions []string
	// FilterActors and FilterProjects populate the pickers, drawn from the
	// entries themselves rather than from the user and project tables: an
	// audit search is usually about someone or something that has since been
	// deleted.
	//
	// Named apart from View.Projects deliberately — an embedded field with the
	// same name is shadowed, and the sidebar quietly rendered this list of
	// strings as if it were the project navigation.
	FilterActors   []string
	FilterProjects []string
	Page           int
	PerPage        int
	HasMore        bool
	// Query is the current filter set as a URL query string, for building
	// paging and export links without rebuilding it in the template.
	//
	// template.URL, not string: in a href="?..." context html/template
	// re-escapes a plain string's '=' and '&', so the server received one
	// mangled key instead of the filters and the export quietly ignored them.
	// url.Values.Encode() output is already correctly encoded.
	Query template.URL
}

// auditFilters is the filter set as it arrives from the form.
//
// Dates are held as the strings the date inputs produce rather than as times,
// so an invalid one round-trips back to the user instead of vanishing.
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
var auditActions = []string{"file", "folder", "project", "share", "member", "settings", "auth"}

// AdminAuditPage shows the instance-wide audit trail.
func (s *Server) AdminAuditPage(w http.ResponseWriter, r *http.Request) {
	const perPage = 100

	page := 1
	if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && n > 1 {
		page = n
	}

	filters := auditFiltersFrom(r)

	query := s.auditQuery(filters)
	query.Limit = perPage
	query.Offset = (page - 1) * perPage

	entries, total, err := s.auditRepo.ListAll(r.Context(), query)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	actors, projects, err := s.auditRepo.DistinctLabels(r.Context())
	if err != nil {
		// The pickers are a convenience; losing them should not lose the page.
		s.logger.Warn("could not load audit filter options", "error", err)
	}

	data := adminAuditView{
		View:           s.view(w, r, "Audit log", "admin.audit"),
		Entries:        derefAll(entries),
		Total:          total,
		Filters:        filters,
		Actions:        auditActions,
		FilterActors:   actors,
		FilterProjects: projects,
		Page:           page,
		PerPage:        perPage,
		HasMore:        page*perPage < total,
		Query:          template.URL(filters.encode()),
	}

	s.render(w, r, "page-admin-audit", data)
}

// auditFiltersFrom reads the filter set out of the query string.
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

// encode renders the filters back into a query string, so paging and export
// links carry the current search without the template assembling one.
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

// auditQuery turns the form's filters into a repository query.
//
// The actor and project filters match the labels stored on the row rather than
// joining to the users and projects tables, because an audit search is most
// often about an account or a project that no longer exists — which is the
// case a join would silently drop.
func (s *Server) auditQuery(f auditFilters) repository.AuditQuery {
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
	if t, err := time.Parse("2006-01-02", f.From); err == nil {
		q.From = &t
	}
	if t, err := time.Parse("2006-01-02", f.To); err == nil {
		end := t.AddDate(0, 0, 1)
		q.To = &end
	}

	q.ActorLabel = f.Actor
	q.ProjectLabel = f.Project

	return q
}

// AdminAuditExport streams the current search as CSV.
//
// An audit question usually ends somewhere other than this page — a ticket, a
// spreadsheet, a reply to whoever asked. Without an export the answer gets
// retyped or screenshotted, and neither survives review.
//
// The export honours the same filters as the page and deliberately ignores
// paging: a hundred rows at a time is a browsing concern, not an evidence one.
func (s *Server) AdminAuditExport(w http.ResponseWriter, r *http.Request) {
	filters := auditFiltersFrom(r)

	query := s.auditQuery(filters)
	query.Limit = repository.AuditMaxLimit
	query.Offset = 0
	// Keep the count for the export so the truncation marker is exact. A
	// result with exactly AuditMaxLimit rows is not necessarily truncated.
	query.SkipCount = false

	entries, total, err := s.auditRepo.ListAll(r.Context(), query)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="filemonk-audit.csv"`)

	cw := csv.NewWriter(w)

	header := []string{"time", "action", "actor", "project", "resource_type", "resource_id", "ip_address", "user_agent", "metadata"}
	if err := cw.Write(header); err != nil {
		s.logger.Warn("audit export failed", "error", err)
		return
	}

	written := 0
	for _, e := range entries {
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
		}
		if err := cw.Write(row); err != nil {
			// The response is already streaming, so there is nothing to say to
			// the client beyond a truncated file. Say it here instead.
			s.logger.Warn("audit export truncated", "error", err, "written", written)
			return
		}
		written++
	}

	if total > len(entries) {
		warning := fmt.Sprintf("# WARNING: audit export truncated after %d of %d matching rows; narrow the filters to export the remaining records", len(entries), total)
		if err := cw.Write([]string{warning}); err != nil {
			s.logger.Warn("audit export truncation marker failed", "error", err, "written", written)
			return
		}
		s.logger.Warn("audit export hit its row cap",
			"exported", len(entries), "cap", repository.AuditMaxLimit)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		s.logger.Warn("audit export truncated", "error", err, "written", written)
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
