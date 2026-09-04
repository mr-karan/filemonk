package web

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
)

const pageSize = 50

type pageNav struct {
	Page    int
	Pages   int
	Total   int
	HasPrev bool
	HasNext bool
	PrevURL string
	NextURL string
}

func pageNumber(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		return 1
	}
	return page
}

func makePageNav(r *http.Request, page, total int) pageNav {
	pages := (total + pageSize - 1) / pageSize
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		page = pages
	}
	makeURL := func(n int) string {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(n))
		return r.URL.Path + "?" + url.Values(q).Encode()
	}
	return pageNav{Page: page, Pages: pages, Total: total, HasPrev: page > 1, HasNext: page < pages, PrevURL: makeURL(page - 1), NextURL: makeURL(page + 1)}
}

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

// ProjectView is embedded by pages scoped to a single project. Perms is
// projected from the same persisted permission codes used by middleware.
type ProjectView struct {
	View
	Project model.Project
	Role    model.Role
	Perms   authorization.Capabilities
}

// NewProjectView builds the shell data for a project-scoped page.
func NewProjectView(
	title, pageID string,
	user *model.User,
	project model.Project,
	role model.Role,
	capabilities authorization.Capabilities,
) ProjectView {
	return ProjectView{
		View:    NewView(title, pageID, user),
		Project: project,
		Role:    role,
		Perms:   capabilities,
	}
}
