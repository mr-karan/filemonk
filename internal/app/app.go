package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/web"
	"github.com/mr-karan/filemonk/ui"
)

const (
	apiV1Path = "/api/v1"
	authPath  = "/auth"
)

type Options struct {
	Logger  *slog.Logger
	Version string

	// Tests exercise the registered jobs explicitly against their own fixtures.
	ManualJobs bool
}

// Application owns the HTTP routes and the resources they use.
type Application struct {
	DB             *repository.DB
	Router         *chi.Mux
	JWTManager     *auth.JWTManager
	StorageManager *storage.Manager
	Settings       *service.SettingsService
	AuditService   *service.AuditService
	JobRunner      *jobs.Runner
	UploadHandler  *handler.UploadHandler

	UserRepo           *repository.UserRepository
	ProjectRepo        *repository.ProjectRepository
	MemberRepo         *repository.MemberRepository
	Tree               *repository.TreeStore
	ObjectDeletionRepo *repository.ObjectDeletionRepository
	GroupRepo          *repository.GroupRepository
	TeamRepo           *repository.TeamRepository
	ShareGrantRepo     *repository.ShareGrantRepository
	ShareLinkRepo      *repository.ShareRepository
	AuditRepo          *repository.AuditRepository
	AuthorizationRepo  *repository.AuthorizationRepository
	Authorizer         *authorization.Evaluator
	UploadRepo         *repository.IncompleteUploadRepository
	PATRepo            *repository.PersonalAccessTokenRepository
	TokenRepo          *repository.TokenRepository

	auth      *handler.AuthHandler
	mail      *service.MailService
	closeOnce sync.Once
}

// OpenDatabase prepares the database for either the server or the bootstrap command.
func OpenDatabase(ctx context.Context, cfg config.DatabaseConfig, logger *slog.Logger) (*repository.DB, error) {
	if cfg.AutoMigrate {
		if err := database.RunMigrations(logger, cfg.URL); err != nil {
			return nil, fmt.Errorf("failed to run migrations: %w", err)
		}
	}
	db, err := repository.NewDB(ctx, cfg.URL, cfg.MaxConns)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	return db, nil
}

// New takes ownership of db, including when application startup fails.
func New(ctx context.Context, cfg *config.Config, db *repository.DB, opts Options) (_ *Application, err error) {
	cleanup := &Application{DB: db}
	defer func() {
		if err != nil {
			cleanup.Close()
		}
	}()
	logger := opts.Logger

	// ── Repositories ──────────────────────────────────────────────────────
	tokenRepo := repository.NewTokenRepository(db)
	patRepo := repository.NewPersonalAccessTokenRepository(db)
	projectRepo := repository.NewProjectRepository(db)
	memberRepo := repository.NewMemberRepository(db)
	tree := repository.NewTreeStore(db)
	objectDeletionRepo := repository.NewObjectDeletionRepository(db)
	uploadRepo := repository.NewIncompleteUploadRepository(db)
	auditRepo := repository.NewAuditRepository(db)
	groupRepo := repository.NewGroupRepository(db)
	teamRepo := repository.NewTeamRepository(db)
	shareGrantRepo := repository.NewShareGrantRepository(db)
	shareLinkRepo := repository.NewShareRepository(db)
	settingsRepo := repository.NewSettingsRepository(db)
	authorizationRepo := repository.NewAuthorizationRepository(db)
	authorizer := authorization.NewEvaluator(authorizationRepo)

	// ── Auth ──────────────────────────────────────────────────────────────
	jwtMgr := auth.NewJWTManager(cfg.Auth.JWTSecret, cfg.Auth.AccessTokenExpiry, cfg.Auth.RefreshTokenExpiry)

	// Single sign-on. This was never constructed: the auth handler was handed a
	// nil manager unconditionally, so a configured provider did nothing at all
	// and /auth/providers answered "none" to a deployment that had set one up.
	//
	// Failing to reach a provider stops the server rather than starting without
	// it, because starting without it means every person who signs in that way
	// is locked out and nothing says why.
	var oidcMgr *auth.OIDCManager
	switch {
	case cfg.Features.EnableOIDC && len(cfg.Auth.OIDC) == 0:
		return nil, fmt.Errorf("features.enable_oidc is set but no providers are configured under auth.oidc")
	case cfg.Features.EnableOIDC:
		oidcMgr, err = auth.NewOIDCManager(ctx, cfg.Auth.OIDC, strings.TrimRight(cfg.Server.BaseURL, "/")+apiV1Path+authPath)
		if err != nil {
			return nil, fmt.Errorf("failed to init OIDC: %w", err)
		}
		logger.Info("OIDC enabled", "providers", strings.Join(oidcMgr.ListProviders(), ", "))
	case len(cfg.Auth.OIDC) > 0:
		// Configuring a provider and getting silence out of it is how the
		// original bug looked from the outside; say so instead.
		logger.Warn("ignoring configured auth.oidc providers because features.enable_oidc is false")
	}

	// ── Storage backends ──────────────────────────────────────────────────
	//
	// Where files live is described by storage_locations, seeded from this
	// config file the first time so an upgrade changes nothing. From then on
	// the database is what the server follows: it is the copy an administrator
	// can see and edit, and a config file that silently disagreed with it would
	// put a project's files somewhere other than where the UI says they are.
	keyring, err := service.NewEncryptionKeyring(
		cfg.Settings.EncryptionKey, cfg.Settings.PreviousEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("failed to load the credential encryption key: %w", err)
	}

	storageConfig, err := service.NewStorageConfigService(
		ctx, repository.NewStorageLocationRepository(db), keyring, cfg.Storage, service.OpenLiveStorageBackend, logger,
	)
	if err != nil {
		return nil, err
	}
	storageMgr := storageConfig.Backends()

	// Refuse to run with projects pointing at a backend that is not set up.
	//
	// The lookup falls back to the default backend when a project names one
	// that was never registered, which does not fail — it quietly stores that
	// project's files somewhere other than where the project says they are.
	// Creating such a project is refused now, but a config change can strand
	// an existing one, and that must be loud and immediate rather than found
	// later by a download that cannot resolve.
	if err := checkProjectBackends(ctx, projectRepo, storageMgr); err != nil {
		return nil, err
	}

	// ── Services ──────────────────────────────────────────────────────────
	auditService := service.NewAuditService(auditRepo, logger)
	cleanup.AuditService = auditService

	// Runtime settings an administrator can change from the UI. Loaded once
	// here and kept in memory; the service reloads on every write.
	settingsService, err := service.NewSettingsService(ctx, settingsRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to load settings: %w", err)
	}

	// Which addresses may hold an account. Installed on the repository rather
	// than checked in a handler, because four paths create accounts and all of
	// them end at UserRepository.Create.
	userRepo := repository.NewUserRepository(db, settingsService.EmailPolicy())

	// Resolves the limits in force for a project or a team, across the four
	// tiers. Read-only: the quota an upload is actually held to is resolved
	// again inside the insert's transaction.
	limitsService := service.NewLimitsService(projectRepo, tree, settingsService, logger)

	operations := files.New(files.Dependencies{
		Tree:       tree,
		Projects:   projectRepo,
		Authorizer: authorizer,
		Audit:      auditService,
		Settings:   settingsService,
		Limits:     limitsService,
		Storage:    storageMgr,
		Deletions:  objectDeletionRepo,
		ShareLinks: shareLinkRepo,
	})

	// ── Handlers ──────────────────────────────────────────────────────────
	// Unused constants do not fail the compiler, which is how maxFileSize and
	// chunkSize sat here duplicating service.DefaultSettings long after the
	// handlers started reading those from the database.
	const uploadTTL = 24 * time.Hour

	projectHandler := handler.NewProjectHandler(projectRepo, userRepo, groupRepo, auditService, storageMgr)
	memberHandler := handler.NewMemberHandler(memberRepo, userRepo, auditService, authorizationRepo, authorizer)
	folderHandler := handler.NewFolderHandler(operations, tree)
	fileHandler := handler.NewFileHandler(operations, tree, auditRepo)
	trashHandler := handler.NewTrashHandler(operations, tree, auditService)
	searchHandler := handler.NewSearchHandler(tree)
	uploadHandler := handler.NewUploadHandler(operations, tree, uploadRepo, storageMgr, settingsService, limitsService, uploadTTL, logger)
	cleanup.UploadHandler = uploadHandler
	// Every limiter is built here rather than inside the handler that uses it,
	// so the limits live in one place and the handlers stay free of config.
	rl := cfg.RateLimit
	loginAttempts := ratelimit.New(rl.LoginAttempts, rl.LoginWindow)
	resetAttempts := ratelimit.New(rl.PasswordResetRequests, rl.PasswordResetRequestWindow)
	resetCooldown := ratelimit.New(rl.PasswordResets, rl.PasswordResetWindow)
	dropLimiter := ratelimit.New(rl.AnonymousUploads, rl.AnonymousUploadWindow)
	sharePasswordLimiter := ratelimit.New(config.SharePasswordFailures, config.SharePasswordWindow)

	// Said out loud at boot. A limiter switched off is a deliberate act, and
	// six months later nobody remembers which environment it was done in.
	for _, off := range []struct {
		key, risk string
		limit     int
	}{
		{"rate_limit.login_attempts", "password guessing is unbounded", rl.LoginAttempts},
		{"rate_limit.password_reset_requests", "one client address can fill the password reset queue", rl.PasswordResetRequests},
		{"rate_limit.password_resets", "one address can flood a colleague's mailbox", rl.PasswordResets},
		{"rate_limit.anonymous_uploads", "a public file-drop link accepts uploads without a ceiling", rl.AnonymousUploads},
	} {
		if off.limit <= 0 {
			logger.Warn("a rate limiter is disabled", "key", off.key, "risk", off.risk)
		}
	}

	shareGrantHandler := handler.NewShareGrantHandler(shareGrantRepo, tree, userRepo, groupRepo, auditService, authorizationRepo, authorizer)
	sharedHandler := handler.NewSharedHandler(operations, shareGrantRepo, tree, projectRepo, authorizer)
	smtpRepo := repository.NewSMTPRepository(db)
	mailService := service.NewMailService(smtpRepo, keyring, cfg.Server.BaseURL, logger)
	cleanup.mail = mailService

	passwordLogin := service.PasswordLogin{Users: userRepo, Tokens: tokenRepo, JWT: jwtMgr, Attempts: loginAttempts}
	authHandler := handler.NewAuthHandler(oidcMgr, cfg.Features.EnableRegistration, jwtMgr, userRepo, tokenRepo, auditService, cfg.Server.BaseURL, passwordLogin, resetAttempts, resetCooldown, mailService, logger)
	cleanup.auth = authHandler
	userHandler := handler.NewUserHandler(userRepo, mailService, auditService)
	groupHandler := handler.NewGroupHandler(groupRepo, userRepo, teamRepo, projectRepo, authorizationRepo)
	roleHandler := handler.NewRoleHandler(authorizationRepo, auditService)
	serviceAccountHandler := handler.NewServiceAccountHandler(userRepo, patRepo)
	patHandler := handler.NewPersonalAccessTokenHandler(patRepo)
	auditHandler := handler.NewAuditHandler(auditRepo)
	smtpHandler := handler.NewSMTPHandler(userRepo, mailService, auditService)
	systemInfo := cfg.SystemInfo()
	settingsHandler := handler.NewSettingsHandler(settingsService, auditService, systemInfo, storageConfig)
	webdavHandler := handler.NewWebDAVHandler(operations, tree, authorizer)

	// ── Background jobs runner (needed by the admin jobs handler too) ─────
	jobRepo := repository.NewJobRepository(db.Pool)
	jobRunner := jobs.NewRunner(jobRepo, logger, jobs.RunnerOptions{})
	cleanup.JobRunner = jobRunner
	jobHandler := handler.NewJobHandler(jobRunner)

	// ── Middleware ────────────────────────────────────────────────────────
	projectMW := middleware.NewProjectMiddleware(projectRepo, authorizer)
	authMW := middleware.NewAuthenticator(jwtMgr, userRepo, patRepo)
	bearerAuth := authMW.Authenticate
	requireAdmin := authMW.RequireAdmin

	webServer, err := web.NewServer(web.Deps{
		PasswordLogin:       passwordLogin,
		Mail:                mailService,
		Logger:              logger,
		BaseURL:             cfg.Server.BaseURL,
		AssetVersion:        assetVersion(logger, opts.Version),
		JWTManager:          jwtMgr,
		UserRepo:            userRepo,
		TokenRepo:           tokenRepo,
		ProjectRepo:         projectRepo,
		Tree:                tree,
		PATRepo:             patRepo,
		ShareRepo:           shareGrantRepo,
		LinkRepo:            shareLinkRepo,
		GroupRepo:           groupRepo,
		TeamRepo:            teamRepo,
		AuditRepo:           auditRepo,
		AuthorizationRepo:   authorizationRepo,
		Authorizer:          authorizer,
		Authenticator:       authMW,
		JobRunner:           jobRunner,
		Settings:            settingsService,
		Limits:              limitsService,
		StorageConfig:       storageConfig,
		SMTPRepo:            smtpRepo,
		SystemInfo:          systemInfo,
		RegistrationEnabled: cfg.Features.EnableRegistration,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialise frontend: %w", err)
	}
	shareHandler := handler.NewShareHandler(operations, shareLinkRepo, tree, projectRepo, storageMgr, auditService, settingsService, dropLimiter, sharePasswordLimiter, webServer.RenderPublicContents, logger)

	// ── Router ────────────────────────────────────────────────────────────
	r := chi.NewRouter()
	// Deliberately not chi's RealIP: that one rewrites RemoteAddr from
	// X-Forwarded-For for every request without asking who sent it, so anyone
	// reaching the server directly can forge their own client address.
	r.Use(middleware.RealIP(cfg.Server.TrustedProxies))
	r.Use(middleware.SecurityHeaders)
	bodyLimit := middleware.RequestBodyLimit(cfg.Server.MaxRequestBodyBytes, cfg.Server.ReadTimeout)
	uploadTimeout := middleware.UploadReadTimeout(cfg.Server.ReadTimeout)
	// Records the client IP and user agent for the audit log. Must run after
	// RealIP so it sees the resolved address.
	r.Use(middleware.RequestInfo)
	// Cookie sessions make every unsafe request forgeable from a same-site
	// sibling origin, which SameSite=Lax does not cover.
	r.Use(middleware.CSRF(cfg.Server.BaseURL))
	r.Use(middleware.Logging(logger))
	r.Use(chimw.Recoverer)

	healthHandler := handler.NewHealthHandler(db, storageMgr, opts.Version)
	r.Get("/health", healthHandler.Health)
	r.Get("/health/live", healthHandler.Health)
	r.Get("/health/ready", healthHandler.Readiness)

	if cfg.Features.EnableMetrics {
		r.Handle(cfg.Features.MetricsPath, metrics.Handler(func() metrics.DBPoolStats {
			s := db.Pool.Stat()
			return metrics.DBPoolStats{
				Acquired:             s.AcquiredConns(),
				Idle:                 s.IdleConns(),
				Constructing:         s.ConstructingConns(),
				Max:                  s.MaxConns(),
				AcquireCount:         s.AcquireCount(),
				EmptyAcquireCount:    s.EmptyAcquireCount(),
				CanceledAcquireCount: s.CanceledAcquireCount(),
				AcquireDuration:      s.AcquireDuration(),
			}
		}))
	}

	// REST API v1
	r.Route(apiV1Path, func(r chi.Router) {
		// Public share link endpoints (no auth required)
		r.Route("/s", func(r chi.Router) {
			shareHandler.RegisterPublicRoutes(r.With(bodyLimit), r.With(uploadTimeout))
		})

		r.With(bodyLimit).Route(authPath, func(r chi.Router) {
			authHandler.RegisterRoutes(r)
		})

		// Authenticated routes
		r.Group(func(r chi.Router) {
			r.Use(bearerAuth)

			ordinary := r.With(bodyLimit)
			ordinary.Route("/users", func(r chi.Router) {
				r.Get("/me", userHandler.GetMe)
				r.Get("/search", userHandler.Search)
				r.Group(func(r chi.Router) {
					r.Use(requireAdmin)
					userHandler.RegisterRoutes(r)
				})
			})

			ordinary.Route("/groups", func(r chi.Router) {
				r.Get("/", groupHandler.List)
				r.Get("/{id}", groupHandler.Get)
				r.Get("/{id}/members", groupHandler.ListMembers)
				r.Group(func(r chi.Router) {
					r.Use(requireAdmin)
					r.Post("/", groupHandler.Create)
					r.Patch("/{id}", groupHandler.Update)
					r.Delete("/{id}", groupHandler.Delete)
					r.Post("/{id}/members", groupHandler.AddMember)
					r.Delete("/{id}/members/{user_id}", groupHandler.RemoveMember)
					r.Put("/{id}/limits", groupHandler.SetLimits)
					r.Post("/{id}/projects", groupHandler.GrantProject)
					r.Delete("/{id}/projects/{project_id}", groupHandler.RevokeProject)
				})
			})

			ordinary.Route("/service-accounts", func(r chi.Router) {
				r.Use(requireAdmin)
				serviceAccountHandler.RegisterRoutes(r)
			})

			ordinary.Route("/admin/jobs", func(r chi.Router) {
				r.Use(requireAdmin)
				jobHandler.RegisterRoutes(r)
			})

			ordinary.Route("/admin/roles", func(r chi.Router) {
				r.Use(requireAdmin)
				roleHandler.RegisterRoutes(r)
			})

			ordinary.Route("/admin/settings", func(r chi.Router) {
				r.Use(requireAdmin)
				settingsHandler.RegisterRoutes(r)
			})

			// The mail relay. Admin only, like every other /admin route, and
			// separate from the settings JSONB because it holds a sealed
			// secret that must never be returned to a client.
			ordinary.Route("/admin/settings/smtp", func(r chi.Router) {
				r.Use(requireAdmin)
				smtpHandler.RegisterRoutes(r)
			})

			ordinary.Route("/tokens", func(r chi.Router) {
				patHandler.RegisterRoutes(r)
			})

			r.Route("/shared", func(r chi.Router) {
				sharedHandler.RegisterRoutes(r.With(bodyLimit), r.With(uploadTimeout))
			})

			r.Route("/projects", func(r chi.Router) {
				r.With(bodyLimit).Get("/", projectHandler.List)
				r.With(bodyLimit).Post("/", projectHandler.Create)

				r.Route("/{slug}", func(r chi.Router) {
					r.Use(projectMW.LoadProject)
					r.With(uploadTimeout).Route("/upload", func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionFileUpload))
						uploadHandler.RegisterRoutes(r)
					})

					r = r.With(bodyLimit)
					r.Get("/", projectHandler.Get)

					r.Group(func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionProjectUpdate))
						r.Patch("/", projectHandler.Update)
					})

					r.Group(func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionProjectDelete))
						r.Delete("/", projectHandler.Delete)
					})

					r.Route("/members", func(r chi.Router) {
						r.With(projectMW.RequireAction(authorization.ActionMemberRead)).Get("/", memberHandler.List)
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionMemberManage))
							r.Post("/", memberHandler.Add)
							r.Patch("/{user_id}", memberHandler.UpdateRole)
							r.Delete("/{user_id}", memberHandler.Remove)
						})
					})

					r.Route("/folders", func(r chi.Router) {
						r.With(projectMW.RequireAction(authorization.ActionFolderRead)).Get("/", folderHandler.ListRoot)
						r.With(projectMW.RequireAction(authorization.ActionFolderRead)).Get("/tree", folderHandler.GetTree)
						r.With(projectMW.RequireAction(authorization.ActionFolderRead)).Get("/{id}", folderHandler.Get)
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionFolderCreate))
							r.Post("/", folderHandler.Create)
						})
						r.With(projectMW.RequireAction(authorization.ActionFolderRename)).Patch("/{id}/name", folderHandler.Rename)
						r.With(projectMW.RequireAction(authorization.ActionFolderMove)).Patch("/{id}/move", folderHandler.Move)
						r.With(projectMW.RequireAction(authorization.ActionFolderRetentionEdit)).Patch("/{id}/retention", folderHandler.UpdateRetention)
						r.With(
							projectMW.RequireAction(authorization.ActionFolderRename),
							projectMW.RequireAction(authorization.ActionFolderMove),
							projectMW.RequireAction(authorization.ActionFolderRetentionEdit),
						).Patch("/{id}", folderHandler.Update)
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionFolderDelete))
							r.Delete("/{id}", folderHandler.Delete)
						})
					})

					r.Route("/files", func(r chi.Router) {
						r.With(projectMW.RequireAction(authorization.ActionFileRead)).Get("/{id}", fileHandler.Get)
						r.With(projectMW.RequireAction(authorization.ActionFileRead)).Get("/{id}/revisions", fileHandler.Revisions)
						r.With(projectMW.RequireAction(authorization.ActionFileDownload)).Get("/{id}/revisions/{revisionID}/download", fileHandler.DownloadRevision)
						r.With(projectMW.RequireAction(authorization.ActionFileUpload), projectMW.RequireAction(authorization.ActionFileDelete)).Post("/{id}/revisions/{revisionID}/restore", fileHandler.RestoreRevision)
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionAuditRead))
							r.Get("/{id}/activity", fileHandler.Activity)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionFileDownload))
							r.Get("/{id}/download", fileHandler.Download)
						})
						r.With(projectMW.RequireAction(authorization.ActionFileRename)).Patch("/{id}/name", fileHandler.Rename)
						r.With(projectMW.RequireAction(authorization.ActionFileMove)).Patch("/{id}/move", fileHandler.Move)
						r.With(projectMW.RequireAction(authorization.ActionFileMetadataEdit)).Patch("/{id}/metadata", fileHandler.UpdateMetadata)
						r.With(
							projectMW.RequireAction(authorization.ActionFileRename),
							projectMW.RequireAction(authorization.ActionFileMove),
							projectMW.RequireAction(authorization.ActionFileMetadataEdit),
						).Patch("/{id}", fileHandler.Update)
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionFileDelete))
							r.Delete("/{id}", fileHandler.Delete)
						})
					})

					// Grants: direct access for a specific user or group.
					r.Route("/shares", func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionShareManage))
						r.Get("/", shareGrantHandler.List)
						r.Post("/", shareGrantHandler.Create)
						r.Delete("/{id}", shareGrantHandler.Delete)
					})

					// Links: public /s/{token} URLs, optionally password-protected.
					r.Route("/share-links", func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionShareManage))
						shareHandler.RegisterProjectRoutes(r)
					})

					// Trash: what deleting now does instead of destroying.
					// Restoring is a delete-level act; purging is not, and is
					// held to project admin.
					r.Route("/trash", func(r chi.Router) {
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionTrashRead))
							r.Get("/", trashHandler.List)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionTrashRestore))
							r.Post("/{id}/restore", trashHandler.Restore)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMW.RequireAction(authorization.ActionTrashPurge))
							r.Delete("/{id}", trashHandler.Purge)
						})
					})

					r.With(
						projectMW.RequireAction(authorization.ActionFolderRead),
						projectMW.RequireAction(authorization.ActionFileRead),
					).Get("/search", searchHandler.Search)
					r.With(
						projectMW.RequireAction(authorization.ActionFolderRead),
						projectMW.RequireAction(authorization.ActionFileRead),
					).Get("/search/uploaders", searchHandler.Uploaders)

					r.Route("/audit", func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionAuditRead))
						auditHandler.RegisterRoutes(r)
					})
				})
			})
		})
	})

	// WebDAV — /dav/{slug}/
	r.With(uploadTimeout).Route("/dav/{slug}", func(r chi.Router) {
		r.Use(authMW.WebDAVAuth)
		r.Use(projectMW.LoadProject)
		r.HandleFunc("/*", webdavHandler.ServeHTTP)
		r.HandleFunc("/", webdavHandler.ServeHTTP)
	})

	// Mount the frontend after REST and WebDAV claim their routes.
	r.With(bodyLimit).Mount("/", webServer.Routes())

	// ── Background jobs ───────────────────────────────────────────────────
	for _, job := range []jobs.Job{
		jobs.NewTTLReaperJob(tree, settingsService.TrashRetentionDays, logger),
		jobs.NewObjectReaperJob(objectDeletionRepo, storageMgr, logger),
		jobs.NewTokenCleanupJob(tokenRepo, logger),
		jobs.NewJobRunCleanupJob(jobRepo, logger),
		jobs.NewReconcilerJob(jobRepo, storageMgr, logger),
	} {
		if err := jobRunner.Register(job); err != nil {
			return nil, fmt.Errorf("failed to register background job %s: %w", job.ID, err)
		}
	}
	if !opts.ManualJobs {
		jobRunner.Start()
	}

	cleanup.Router = r
	cleanup.JWTManager = jwtMgr
	cleanup.StorageManager = storageMgr
	cleanup.Settings = settingsService
	cleanup.UserRepo = userRepo
	cleanup.ProjectRepo = projectRepo
	cleanup.MemberRepo = memberRepo
	cleanup.Tree = tree
	cleanup.ObjectDeletionRepo = objectDeletionRepo
	cleanup.GroupRepo = groupRepo
	cleanup.TeamRepo = teamRepo
	cleanup.ShareGrantRepo = shareGrantRepo
	cleanup.ShareLinkRepo = shareLinkRepo
	cleanup.AuditRepo = auditRepo
	cleanup.AuthorizationRepo = authorizationRepo
	cleanup.Authorizer = authorizer
	cleanup.UploadRepo = uploadRepo
	cleanup.PATRepo = patRepo
	cleanup.TokenRepo = tokenRepo
	return cleanup, nil
}

// Close runs after the caller has drained HTTP requests. Upload publication,
// jobs and password reset work finish before mail, audit and the database.
func (a *Application) Close() {
	a.closeOnce.Do(func() {
		if a.UploadHandler != nil {
			a.UploadHandler.Wait()
		}
		if a.JobRunner != nil {
			a.JobRunner.Stop()
		}
		if a.auth != nil {
			a.auth.Close()
		}
		if a.mail != nil {
			a.mail.Close()
		}
		if a.AuditService != nil {
			a.AuditService.Stop()
		}
		a.DB.Close()
	})
}

// checkProjectBackends refuses to start if any project names a storage backend
// this server has not configured.
func checkProjectBackends(ctx context.Context, projects *repository.ProjectRepository, storageMgr *storage.Manager) error {
	rows, err := projects.StorageBackendSummary(ctx)
	if err != nil {
		return err
	}

	var problems []string
	for _, row := range rows {
		backend := row.Backend
		count := int(row.Count)
		example := row.Example
		if !storageMgr.IsConfigured(backend) {
			problems = append(problems, fmt.Sprintf(
				"%d project(s) use %q (for example %q)", count, backend, example))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf(
			"%s; configured backends are: %s — fix the configuration or move those projects",
			strings.Join(problems, "; "), strings.Join(storageMgr.Configured(), ", "))
	}

	return nil
}

// assetVersion is the cache-busting token appended to every static asset URL.
//
// It used to be the build's version string, which is "dev" unless a release
// sets it — so the token never changed, and a browser that had cached main.js
// kept serving it after every deploy. The symptom is the worst kind: the
// server is correct, the new code is present, and the user sees the old
// behaviour with no error anywhere.
//
// Hashing the built assets means the token changes exactly when they do:
// every deploy that changes the frontend busts the cache, and one that does
// not leaves it alone.
func assetVersion(logger *slog.Logger, version string) string {
	dist, err := fs.Sub(ui.FS, "dist")
	if err != nil {
		logger.Warn("could not read assets to version them; falling back to the build version", "error", err)
		return version
	}

	h := sha256.New()
	err = fs.WalkDir(dist, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		f, err := dist.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()

		// The name matters as well as the contents: a renamed chunk changes
		// what the page loads even when the bytes are identical.
		if _, err := io.WriteString(h, path); err != nil {
			return err
		}
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		logger.Warn("could not hash assets; falling back to the build version", "error", err)
		return version
	}

	return hex.EncodeToString(h.Sum(nil))[:12]
}
