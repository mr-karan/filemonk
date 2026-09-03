package web

import (
	"github.com/mr-karan/filemonk/internal/model"
)

// View is embedded by every page's data struct. It carries what the shell
// (topnav, sidebar, <head>) needs, independent of the page itself.
type View struct {
	// Title is the <title> and usually the page heading.
	Title string
	// PageID selects the active sidebar item, e.g. "projects" or
	// "admin.users". Dotted values also expand their parent nav group.
	PageID string
	// User is the authenticated user, nil on public pages.
	User *model.User
	// Projects populates the sidebar's project list.
	Projects []model.Project
}

// NewView builds the shell data for a page.
func NewView(title, pageID string, user *model.User) View {
	return View{Title: title, PageID: pageID, User: user}
}

// IsAdmin reports whether the viewer may see admin-only navigation.
func (v View) IsAdmin() bool {
	return v.User != nil && v.User.IsAdmin
}

// ProjectView is embedded by pages scoped to a single project. Perms comes
// from model.GetPermissions so templates and the RBAC middleware agree on
// what the viewer may do; it only decides whether a control is drawn.
type ProjectView struct {
	View
	Project model.Project
	Role    model.Role
	Perms   model.Permission
}

// NewProjectView builds the shell data for a project-scoped page.
func NewProjectView(title, pageID string, user *model.User, project model.Project, role model.Role) ProjectView {
	return ProjectView{
		View:    NewView(title, pageID, user),
		Project: project,
		Role:    role,
		Perms:   model.GetPermissions(role),
	}
}
