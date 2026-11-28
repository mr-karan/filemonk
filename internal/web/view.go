package web

import (
	"math"
	"net/http"
	"strconv"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
)

const pageSize = 50

type pageNav struct {
	Page          int
	Pages         int
	Total         int
	PrevURL       string
	NextURL       string
	PreviousLabel string
	NextLabel     string
	TestPrefix    string
	Note          string
}

func pageNumber(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return min(max(1, page), math.MaxInt32/100)
}

func makePageNav(r *http.Request, page, total, size int) pageNav {
	pages := max(1, (total+size-1)/size)
	makeURL := func(n int) string {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(n))
		return r.URL.Path + "?" + q.Encode()
	}
	nav := pageNav{Page: page, Pages: pages, Total: total}
	if page > 1 {
		nav.PrevURL = makeURL(min(page-1, pages))
	}
	if page < pages {
		nav.NextURL = makeURL(page + 1)
	}
	return nav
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
	// SidebarProjects populates the sidebar's project list.
	SidebarProjects []model.Project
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
	Perms   authorization.Capabilities
}
