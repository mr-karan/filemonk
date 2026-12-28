package web

import (
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/oauth"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/ui"
)

// Server renders the HTML frontend. It reads through the same repositories
// the JSON API uses; page scripts call that API for mutations, so there is
// exactly one implementation of every write path.
type Server struct {
	deps        Deps
	renderer    *Renderer
	auditLabels *auditLabelCache
}

type Deps struct {
	Logger       *slog.Logger
	BaseURL      string
	AssetVersion string
	Version      string

	JWTManager          *auth.JWTManager
	UserRepo            *repository.UserRepository
	TokenRepo           *repository.TokenRepository
	ProjectRepo         *repository.ProjectRepository
	Tree                *repository.TreeStore
	Files               *files.Operations
	PATRepo             *repository.PersonalAccessTokenRepository
	ShareRepo           *repository.ShareGrantRepository
	LinkRepo            *repository.ShareRepository
	GroupRepo           *repository.GroupRepository
	TeamRepo            *repository.TeamRepository
	AuthorizationRepo   *repository.AuthorizationRepository
	Authorizer          *authorization.Evaluator
	Authenticator       *middleware.Authenticator
	AuditRepo           *repository.AuditRepository
	Audit               *service.AuditService
	JobRunner           *jobs.Runner
	Settings            *service.SettingsService
	PersonalWorkspace   *service.PersonalWorkspaceService
	FolderWatches       *service.FolderWatchService
	FileTTLBackfill     *repository.FileTTLBackfill
	Limits              *service.LimitsService
	StorageConfig       *service.StorageConfigService
	SystemInfo          service.SystemInfo
	Status              *service.StatusService
	RegistrationEnabled bool
	// AgentAccess says that the MCP endpoint is on.
	AgentAccess   bool
	OIDCProviders []auth.ProviderInfo

	// Apps that sign people in through OAuth. BaseURLs names the server to them.
	BaseURLs   httpx.BaseURLs
	AppRepo    *repository.ConnectedAppRepository
	AppClients *oauth.Clients
	// AppRequests bounds how often one person makes FileMonk load a document.
	AppRequests *ratelimit.Limiter

	PasswordLogin service.PasswordLogin

	// Mail decides whether the sign-in page offers a password reset.
	Mail *service.MailService

	Webhooks    *service.WebhookService
	WebhookRepo *repository.WebhookRepository
}

func NewServer(d Deps) (*Server, error) {
	renderer, err := NewRenderer(d.BaseURL, d.AssetVersion, d.Version, d.Settings)
	if err != nil {
		return nil, err
	}

	return &Server{deps: d, renderer: renderer, auditLabels: newAuditLabelCache(d.AuditRepo)}, nil
}

// Routes returns the page router. Mount it last, at "/", so the JSON API and
// WebDAV keep their paths.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()

	r.Handle("/static/*", http.StripPrefix("/static/", staticHandler(ui.FS, ui.Embedded, s.deps.AssetVersion)))

	// Sign-in is public, but it still needs to know when the visitor already has
	// a session. Loading it optionally makes the redirect in LoginPage real and
	// prevents a direct POST from silently switching an authenticated browser
	// to a different account.
	r.Group(func(r chi.Router) {
		r.Use(s.deps.Authenticator.SessionAuth(true))
		r.Get("/login", s.LoginPage)
		r.Post("/login", s.LoginSubmit)
	})
	r.Post("/logout", s.Logout)
	r.Get("/invite", s.InvitePage)
	r.Get("/reset", s.ResetPage)

	// Public share links render for signed-in and anonymous visitors alike.
	r.Group(func(r chi.Router) {
		r.Use(s.deps.Authenticator.SessionAuth(true))
		r.Get("/s/{token}", s.SharePage)
	})

	r.Group(func(r chi.Router) {
		r.Use(s.deps.Authenticator.SessionAuth(false))

		r.Get("/", s.ProjectsPage)
		r.Get("/my-files", s.PersonalWorkspacePage)
		r.Get("/shared", s.SharedPage)
		r.Get("/shared/folders/{folderID}", s.SharedFolderPage)
		r.Get("/account", s.AccountPage)
		r.Get("/tokens", s.TokensPage)
		if s.deps.AgentAccess {
			r.Get("/oauth/authorize", s.AuthorizePage)
			r.Post("/oauth/authorize", s.AuthorizeSubmit)
		}

		r.Route("/p/{slug}", func(r chi.Router) {
			r.Get("/", s.BrowserPage)
			r.Get("/folders/{folderID}", s.BrowserPage)
			r.Get("/trash", s.TrashPage)
			r.Get("/audit", s.ProjectAuditPage)
			r.Get("/webhooks", s.WebhooksPage)
			r.Get("/webhooks/{id}", s.WebhookDeliveriesPage)
			r.Get("/files/{id}/versions", s.RevisionsPage)
		})

		r.Route("/admin", func(r chi.Router) {
			r.Use(s.requireAdmin)
			r.Get("/", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/admin/status", http.StatusSeeOther)
			})
			r.Get("/status", s.AdminStatusPage)
			r.Get("/users", s.AdminUsersPage)
			r.Get("/groups", s.AdminGroupsPage)
			r.Get("/groups/{id}", s.AdminGroupPage)
			r.Get("/service-accounts", s.AdminServiceAccountsPage)
			r.Get("/service-accounts/{id}/tokens", s.ServiceTokensPage)
			r.Get("/projects", s.AdminProjectsPage)
			r.Get("/personal-workspaces", s.AdminPersonalWorkspacesPage)
			r.Get("/roles", s.AdminRolesPage)
			// Settings is a section with pages inside it. The bare path
			// redirects rather than rendering, so there is one URL per subject
			// and a link into any of them survives.
			r.Get("/settings", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/admin/settings/files", http.StatusSeeOther)
			})
			r.Get("/settings/files", s.AdminSettingsFilesPage)
			r.Get("/settings/sharing", s.AdminSettingsSharingPage)
			r.Get("/settings/accounts", s.AdminSettingsAccountsPage)
			r.Get("/settings/storage", s.AdminSettingsStoragePage)
			r.Get("/settings/mail", s.AdminSettingsMailPage)
			r.Get("/settings/system", s.AdminSettingsSystemPage)
			r.Get("/audit", s.AdminAuditPage)
			r.Get("/audit/export", s.AdminAuditExport)
			r.Get("/jobs", s.AdminJobsPage)
		})
	})

	r.NotFound(s.NotFoundPage)

	return r
}

// requireAdmin gates the admin section, rendering a 403 page rather than the
// JSON error the API middleware returns.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := middleware.GetUserFromContext(r.Context())
		if user == nil || !user.IsAdmin {
			s.errorPage(w, r, http.StatusForbidden, "Not allowed",
				"You need administrator access to view this page.")
			return
		}
		next.ServeHTTP(w, r.WithContext(r.Context()))
	})
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	if err := s.renderer.HTML(w, http.StatusOK, name, data); err != nil {
		s.deps.Logger.Error("failed to render page", "template", name, "path", middleware.RedactPath(r.URL.Path), "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) page(r *http.Request, title, pageID string) View {
	user := middleware.GetUserFromContext(r.Context())
	return View{
		Title: title, PageID: pageID, User: user, SidebarProjects: s.sidebarProjects(r, user),
		ShowMyFiles:      s.deps.PersonalWorkspace.ShowNavigation(user),
		PendingApprovals: s.pendingApprovals(r, user),
	}
}

func (s *Server) pendingApprovals(r *http.Request, user *model.User) int {
	if user == nil || !user.IsAdmin {
		return 0
	}
	count, err := s.deps.UserRepo.CountPendingApprovals(r.Context())
	if err != nil {
		s.deps.Logger.Warn("failed to count accounts waiting for approval", "error", err)
	}
	return count
}

func (s *Server) projectPage(r *http.Request, title, pageID string, project *model.Project, capabilities authorization.Capabilities) ProjectView {
	return ProjectView{View: s.page(r, title, pageID), Project: *project, Perms: capabilities}
}

// sidebarProjects loads the bounded project list shown in the sidebar. A
// failure here degrades the nav but must not fail the page, so it only warns.
func (s *Server) sidebarProjects(r *http.Request, user *model.User) []model.Project {
	if user == nil {
		return nil
	}

	const sidebarLimit = 20
	// The project list may include one personal workspace.
	projects, _, err := authorization.ListAccessibleProjects(r.Context(), s.deps.ProjectRepo, authorization.PrincipalFromUser(user), sidebarLimit+1, 0)
	if err != nil {
		s.deps.Logger.Warn("failed to list projects for sidebar", "error", err)
		return nil
	}

	projects = slices.DeleteFunc(projects, func(project *model.Project) bool {
		return project.PersonalOwnerID != nil
	})
	return derefAll(projects[:min(sidebarLimit, len(projects))])
}

// derefAll flattens a slice of pointers for template use, where a nil entry
// would render as "<nil>".
func derefAll[T any](in []*T) []T {
	out := make([]T, 0, len(in))
	for _, p := range in {
		if p != nil {
			out = append(out, *p)
		}
	}
	return out
}

func (s *Server) projectContext(r *http.Request) (*model.Project, authorization.Capabilities, error) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		return nil, authorization.Capabilities{}, errUnauthorized
	}

	project, err := s.deps.ProjectRepo.GetBySlug(r.Context(), chi.URLParam(r, "slug"))
	if err != nil {
		return nil, authorization.Capabilities{}, err
	}
	if project == nil {
		return nil, authorization.Capabilities{}, errNotFound
	}

	capabilities, err := s.deps.Authorizer.ProjectCapabilities(r.Context(), authorization.PrincipalFromUser(user), project.ID)
	if authorization.IsDenied(err) {
		return nil, authorization.Capabilities{}, errForbidden
	}
	if err != nil {
		return nil, authorization.Capabilities{}, err
	}
	capabilities.CanManageWebhooks = capabilities.CanManageWebhooks && s.deps.Webhooks.Enabled()
	return project, capabilities, nil
}
