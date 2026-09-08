package web

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// Server renders the HTML frontend. It reads through the same repositories
// the JSON API uses; page scripts call that API for mutations, so there is
// exactly one implementation of every write path.
type Server struct {
	renderer *Renderer
	logger   *slog.Logger
	baseURL  string

	jwtManager        *auth.JWTManager
	userRepo          *repository.UserRepository
	tokenRepo         *repository.TokenRepository
	projectRepo       *repository.ProjectRepository
	memberRepo        *repository.MemberRepository
	folderRepo        *repository.FolderRepository
	fileRepo          *repository.FileRepository
	trashRepo         *repository.TrashRepository
	patRepo           *repository.PersonalAccessTokenRepository
	shareRepo         *repository.ShareGrantRepository
	linkRepo          *repository.ShareRepository
	groupRepo         *repository.GroupRepository
	teamRepo          *repository.TeamRepository
	authorizationRepo *repository.AuthorizationRepository
	auditRepo         *repository.AuditRepository
	jobRunner         *jobs.Runner
	settings          *service.SettingsService
	limits            *service.LimitsService

	// loginAttempts is shared with the JSON login endpoint — the same password
	// check behind a different door.
	loginAttempts *ratelimit.Limiter

	// mail decides one thing here: whether the sign-in page offers a password
	// reset. Rendered server-side rather than fetched, so the control is either
	// there on first paint or never appears — a link that materialises a moment
	// later reads as a glitch, and one that vanishes reads worse.
	mail *service.MailService
}

// Deps carries the collaborators the frontend needs.
type Deps struct {
	Logger       *slog.Logger
	BaseURL      string
	AssetVersion string

	JWTManager        *auth.JWTManager
	UserRepo          *repository.UserRepository
	TokenRepo         *repository.TokenRepository
	ProjectRepo       *repository.ProjectRepository
	MemberRepo        *repository.MemberRepository
	FolderRepo        *repository.FolderRepository
	FileRepo          *repository.FileRepository
	TrashRepo         *repository.TrashRepository
	PATRepo           *repository.PersonalAccessTokenRepository
	ShareRepo         *repository.ShareGrantRepository
	LinkRepo          *repository.ShareRepository
	GroupRepo         *repository.GroupRepository
	TeamRepo          *repository.TeamRepository
	AuthorizationRepo *repository.AuthorizationRepository
	AuditRepo         *repository.AuditRepository
	JobRunner         *jobs.Runner
	Settings          *service.SettingsService
	Limits            *service.LimitsService

	// LoginAttempts is shared with the JSON login endpoint — the same password
	// check behind a different door.
	LoginAttempts *ratelimit.Limiter

	// Mail decides whether the sign-in page offers a password reset.
	Mail *service.MailService
}

// NewServer builds the frontend server and parses its templates.
func NewServer(d Deps) (*Server, error) {
	renderer, err := NewRenderer(d.BaseURL, d.AssetVersion, d.Settings)
	if err != nil {
		return nil, err
	}

	return &Server{
		renderer:          renderer,
		logger:            d.Logger,
		baseURL:           d.BaseURL,
		jwtManager:        d.JWTManager,
		userRepo:          d.UserRepo,
		tokenRepo:         d.TokenRepo,
		projectRepo:       d.ProjectRepo,
		memberRepo:        d.MemberRepo,
		folderRepo:        d.FolderRepo,
		fileRepo:          d.FileRepo,
		trashRepo:         d.TrashRepo,
		patRepo:           d.PATRepo,
		shareRepo:         d.ShareRepo,
		linkRepo:          d.LinkRepo,
		groupRepo:         d.GroupRepo,
		teamRepo:          d.TeamRepo,
		authorizationRepo: d.AuthorizationRepo,
		auditRepo:         d.AuditRepo,
		jobRunner:         d.JobRunner,
		settings:          d.Settings,
		limits:            d.Limits,

		loginAttempts: d.LoginAttempts,
		mail:          d.Mail,
	}, nil
}

// Routes returns the page router. Mount it last, at "/", so the JSON API and
// WebDAV keep their paths.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()

	// Static assets, served straight from ui/dist.
	r.Handle("/static/*", http.StripPrefix("/static/", s.staticHandler()))

	// Sign-in is public, but it still needs to know when the visitor already has
	// a session. Loading it optionally makes the redirect in LoginPage real and
	// prevents a direct POST from silently switching an authenticated browser
	// to a different account.
	r.Group(func(r chi.Router) {
		r.Use(middleware.OptionalSessionAuth(s.jwtManager, s.userRepo, s.tokenRepo, s.baseURL))
		r.Get("/login", s.LoginPage)
		r.Post("/login", s.LoginSubmit)
	})
	r.Post("/logout", s.Logout)
	// Where an invited person redeems their token; they have no session yet.
	r.Get("/invite", s.InvitePage)
	// The same form, reached from a reset mail. Same handler, different words.
	r.Get("/reset", s.ResetPage)

	// Public share links render for signed-in and anonymous visitors alike.
	r.Group(func(r chi.Router) {
		r.Use(middleware.OptionalSessionAuth(s.jwtManager, s.userRepo, s.tokenRepo, s.baseURL))
		r.Get("/s/{token}", s.SharePage)
	})

	// Everything else requires a session.
	r.Group(func(r chi.Router) {
		r.Use(middleware.SessionAuth(s.jwtManager, s.userRepo, s.tokenRepo, s.baseURL))

		r.Get("/", s.ProjectsPage)
		r.Get("/shared", s.SharedPage)
		r.Get("/shared/folders/{folderID}", s.SharedFolderPage)
		r.Get("/tokens", s.TokensPage)

		r.Route("/p/{slug}", func(r chi.Router) {
			r.Get("/", s.BrowserPage)
			r.Get("/folders/{folderID}", s.BrowserPage)
			r.Get("/trash", s.TrashPage)
			r.Get("/files/{id}/versions", s.RevisionsPage)
		})

		r.Route("/admin", func(r chi.Router) {
			r.Use(s.requireAdmin)
			r.Get("/", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
			})
			r.Get("/users", s.AdminUsersPage)
			r.Get("/groups", s.AdminGroupsPage)
			r.Get("/groups/{id}", s.AdminGroupPage)
			r.Get("/service-accounts", s.AdminServiceAccountsPage)
			r.Get("/projects", s.AdminProjectsPage)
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

// render executes a page, logging and reporting failures as a 500 page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	if err := s.renderer.HTML(w, http.StatusOK, name, data); err != nil {
		s.logger.Error("failed to render page", "template", name, "path", r.URL.Path, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

// view builds the shell data for an authenticated page, including the
// sidebar's project list and any pending flash message.
func (s *Server) view(w http.ResponseWriter, r *http.Request, title, pageID string) View {
	user := middleware.GetUserFromContext(r.Context())

	v := NewView(title, pageID, user)
	v.Projects = s.sidebarProjects(r, user)

	return v
}

// sidebarProjects loads the bounded project list shown in the sidebar. A
// failure here degrades the nav but must not fail the page, so it only warns.
func (s *Server) sidebarProjects(r *http.Request, user *model.User) []model.Project {
	if user == nil {
		return nil
	}

	projects, _, err := middleware.ListAccessibleProjects(r.Context(), s.projectRepo, user, 20, 0)
	if err != nil {
		s.logger.Warn("failed to list projects for sidebar", "error", err)
		return nil
	}

	return derefAll(projects)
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

// projectContext resolves the {slug} route param and the viewer's role in it.
func (s *Server) projectContext(r *http.Request) (*model.Project, model.Role, authorization.Capabilities, error) {
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		return nil, "", authorization.Capabilities{}, errUnauthorized
	}

	project, err := s.projectRepo.GetBySlug(r.Context(), chi.URLParam(r, "slug"))
	if err != nil {
		return nil, "", authorization.Capabilities{}, err
	}
	if project == nil {
		return nil, "", authorization.Capabilities{}, errNotFound
	}

	if user.IsAdmin {
		return project, model.RoleAdmin, authorization.ProjectAdminCapabilities(), nil
	}

	role, ok, err := middleware.EffectiveProjectRole(r.Context(), s.memberRepo, user, project.ID)
	if err != nil {
		return nil, "", authorization.Capabilities{}, err
	}
	if !ok {
		return nil, "", authorization.Capabilities{}, errForbidden
	}

	access, err := s.authorizationRepo.ResolveEffectiveAccess(
		r.Context(), user.ID, project.ID, string(authorization.ResourceProject), nil,
	)
	if err != nil {
		return nil, "", authorization.Capabilities{}, err
	}
	if !access.HasBinding {
		return nil, "", authorization.Capabilities{}, errForbidden
	}

	return project, role, authorization.FromPermissionCodes(access.PermissionCodes), nil
}
