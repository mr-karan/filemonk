// Command server is the FileMonk HTTP server. It serves the JSON API,
// WebDAV, and the server-rendered frontend from a single binary.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/lmittmann/tint"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/web"
	"github.com/mr-karan/filemonk/ui"
)

var (
	configPath = flag.String("config", "", "path to HUML config file")

	// A fresh install has no users and no registration endpoint, so there is
	// otherwise no way to get the first administrator in.
	createAdminEmail = flag.String("create-admin", "", "create or update an administrator with this email, then exit (password from "+adminPasswordEnv+")")
	createAdminName  = flag.String("admin-name", "", "display name for -create-admin (defaults to the email)")
	createAdminIsAdm = flag.Bool("admin", true, "whether -create-admin grants administrator rights")
	showVersion      = flag.Bool("version", false, "print the FileMonk server version and exit")

	version = "dev"
)

func main() {
	flag.Parse()

	if *showVersion {
		fmt.Printf("filemonk-server %s\n", version)
		return
	}

	// The logger before config is read, which is the one that reports a config
	// that cannot be read. Its format is guessed from whether a person is
	// watching: log.format is not known yet, and a stack of JSON at a terminal
	// is a poor way to be told a file has a typo in it.
	logger := slog.New(bootstrapHandler())
	slog.SetDefault(logger)

	if *createAdminEmail != "" {
		if err := createAdmin(logger, *createAdminEmail, *createAdminName, *createAdminIsAdm); err != nil {
			logger.Error("failed to create administrator", "error", err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		// slog.Default, not the bootstrap logger: run replaces it once
		// log.format is known, and the last line the operator sees should be
		// in the format they configured rather than the one used before the
		// config was read.
		slog.Default().Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Adjust log level from config.
	logLevel := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	// JSON is the production interface: stdout is collected into the log
	// platform, and a machine reads it. "text" is for a person watching a
	// terminal, and slog's own text handler is logfmt — correct, and hard to
	// scan when every line carries a trace ID and eight attributes.
	var logHandler slog.Handler
	if cfg.Log.Format == "text" {
		logHandler = tint.NewTextHandler(os.Stdout, &tint.Options{
			Level:      logLevel,
			TimeFormat: "15:04:05.000",
			// Colour only when something is there to render it. Piped into a
			// file or a collector, escape codes are noise that breaks grep.
			NoColor: !isTerminal(os.Stdout),
		})
	} else {
		logHandler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	}
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	logger.Info("starting FileMonk server", "version", version)

	// ── Database ──────────────────────────────────────────────────────────
	ctx := context.Background()
	if cfg.Database.AutoMigrate {
		if err := database.RunMigrations(logger, cfg.Database.URL); err != nil {
			return fmt.Errorf("failed to run migrations: %w", err)
		}
	}

	db, err := repository.NewDB(ctx, cfg.Database.URL, cfg.Database.MaxConns)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer db.Close()

	logger.Info("database connected")

	// Pool health, read from pgx at scrape time. Registered here because this
	// is where the pool exists; the metric names live in the metrics package.
	metrics.RegisterDBPool(func() metrics.DBPoolStats {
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
	})

	// ── Repositories ──────────────────────────────────────────────────────
	userRepo := repository.NewUserRepository(db)
	tokenRepo := repository.NewTokenRepository(db)
	patRepo := repository.NewPersonalAccessTokenRepository(db)
	projectRepo := repository.NewProjectRepository(db)
	memberRepo := repository.NewMemberRepository(db)
	folderRepo := repository.NewFolderRepository(db)
	fileRepo := repository.NewFileRepository(db)
	trashRepo := repository.NewTrashRepository(db)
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
	accessExpiry := cfg.Auth.AccessTokenExpiry
	refreshExpiry := cfg.Auth.RefreshTokenExpiry
	if accessExpiry == 0 {
		accessExpiry = 15 * time.Minute
	}
	if refreshExpiry == 0 {
		refreshExpiry = 7 * 24 * time.Hour
	}
	jwtMgr := auth.NewJWTManager(cfg.Auth.JWTSecret, accessExpiry, refreshExpiry)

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
		return fmt.Errorf("features.enable_oidc is set but no providers are configured under auth.oidc")
	case cfg.Features.EnableOIDC:
		oidcMgr, err = auth.NewOIDCManager(ctx, &cfg.Auth, cfg.Server.BaseURL)
		if err != nil {
			return fmt.Errorf("failed to init OIDC: %w", err)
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
		return fmt.Errorf("failed to load the credential encryption key: %w", err)
	}

	storageConfig := service.NewStorageConfigService(
		repository.NewStorageLocationRepository(db), keyring, service.LiveStorageProbe, logger,
	).WithBootstrapS3(cfg.Storage.S3)

	if err := storageConfig.SeedFromConfig(ctx, cfg.Storage); err != nil {
		return fmt.Errorf("failed to seed storage locations: %w", err)
	}

	defaultBackend := model.StorageBackend(cfg.Storage.DefaultBackend)
	storageMgr := storage.NewManager(defaultBackend)

	// Registering backends is a function rather than inline code because the
	// settings page can change storage credentials at runtime, and a
	// credential written to the database that the running process never picks
	// up is worse than one it refuses: the page says "stored and encrypted"
	// while every upload keeps signing with the revoked key.
	registerBackends := func(ctx context.Context) error {
		if local, err := storageConfig.Resolve(ctx, model.StorageBackendLocal); err == nil {
			if local.Location.Root != cfg.Storage.Local.RootDir {
				logger.Warn("the local storage root in the database differs from the config file; the database wins",
					"configured", cfg.Storage.Local.RootDir, "in_use", local.Location.Root)
			}
			localBackend, err := storage.NewLocalBackend(local.Location.Root, cfg.Storage.Local.BaseURL)
			if err != nil {
				// Not fatal. A local location is seeded on first boot whether or
				// not anything will use it, so an S3-only deployment — the
				// normal production shape — would otherwise crash-loop on a
				// directory it never touches. Worse, the seeded root is frozen
				// into the database on that first boot, so correcting the
				// config afterwards changed nothing and the loop continued.
				//
				// Leaving it unregistered is safe because checkProjectBackends
				// refuses to start if any project actually stores here, and
				// project creation rejects a backend that is not configured. A
				// deployment that needs local storage still fails, loudly and
				// with the reason; one that does not, starts.
				logger.Error("local storage is unavailable and will not be offered",
					"root", local.Location.Root,
					"error", err,
					"detail", "set storage.local.root_dir (FILEMONK_STORAGE__LOCAL__ROOT_DIR) to a writable path, "+
						"or ignore this if every project uses S3",
				)
			} else {
				storageMgr.RegisterBackend(model.StorageBackendLocal, localBackend)
			}
		} else if !errors.Is(err, repository.ErrStorageLocationNotFound) {
			return fmt.Errorf("failed to resolve the local storage location: %w", err)
		}

		if s3, err := storageConfig.Resolve(ctx, model.StorageBackendS3); err == nil {
			presignExpiry := s3.PresignExpiry
			if presignExpiry == 0 {
				presignExpiry = time.Hour
			}
			s3Backend, err := storage.NewS3Backend(ctx, storage.S3Config{
				Endpoint:        s3.Location.Endpoint,
				PublicEndpoint:  s3.Location.PublicEndpoint,
				Region:          s3.Location.Region,
				Bucket:          s3.Location.Bucket,
				AccessKeyID:     s3.Credentials.AccessKeyID,
				SecretAccessKey: s3.Credentials.SecretAccessKey,
				ForcePathStyle:  s3.Location.Addressing == repository.AddressingPath,
				PresignExpiry:   presignExpiry,
			})
			if err != nil {
				return fmt.Errorf("failed to init S3 storage: %w", err)
			}
			storageMgr.RegisterBackend(model.StorageBackendS3, s3Backend)
			logger.Info("S3 storage backend registered",
				"bucket", s3.Location.Bucket, "credentials", s3.Location.CredentialMode)
		} else if !errors.Is(err, repository.ErrStorageLocationNotFound) {
			return fmt.Errorf("failed to resolve the S3 storage location: %w", err)
		}

		return nil
	}

	if err := registerBackends(ctx); err != nil {
		return err
	}

	// Re-registering after a credential change is safe because a location's
	// identity — bucket, endpoint, root — is immutable once it holds data, so
	// a reload can only ever swap the keys used to reach the same place.
	storageConfig.OnChange(func() {
		if err := registerBackends(context.Background()); err != nil {
			logger.Error("failed to reload storage backends after a settings change",
				"error", err,
				"detail", "the running process is still using the previous configuration")
		} else {
			logger.Info("storage backends reloaded after a settings change")
		}
	})

	// Refuse to run with projects pointing at a backend that is not set up.
	//
	// The lookup falls back to the default backend when a project names one
	// that was never registered, which does not fail — it quietly stores that
	// project's files somewhere other than where the project says they are.
	// Creating such a project is refused now, but a config change can strand
	// an existing one, and that must be loud and immediate rather than found
	// later by a download that cannot resolve.
	if err := checkProjectBackends(ctx, db, storageMgr, logger); err != nil {
		return err
	}

	// ── Services ──────────────────────────────────────────────────────────
	auditService := service.NewAuditService(auditRepo, logger)
	auditService.Start(ctx)
	defer auditService.Stop()

	// Runtime settings an administrator can change from the UI. Loaded once
	// here and kept in memory; the service reloads on every write.
	settingsService, err := service.NewSettingsService(ctx, settingsRepo)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	// Which addresses may hold an account. Installed on the repository rather
	// than checked in a handler, because four paths create accounts and all of
	// them end at UserRepository.Create.
	userRepo.WithEmailPolicy(settingsService.EmailPolicy())

	// Resolves the limits in force for a project or a team, across the four
	// tiers. Read-only: the quota an upload is actually held to is resolved
	// again inside the insert's transaction.
	limitsService := service.NewLimitsService(projectRepo, folderRepo, settingsService, logger)

	// ── Handlers ──────────────────────────────────────────────────────────
	// Unused constants do not fail the compiler, which is how maxFileSize and
	// chunkSize sat here duplicating service.DefaultSettings long after the
	// handlers started reading those from the database.
	const uploadTTL = 24 * time.Hour

	projectHandler := handler.NewProjectHandler(projectRepo, memberRepo, folderRepo, userRepo, groupRepo, auditService, storageMgr, objectDeletionRepo, logger)
	memberHandler := handler.NewMemberHandler(memberRepo, userRepo, auditService).WithRoles(authorizationRepo)
	folderHandler := handler.NewFolderHandler(folderRepo, fileRepo, trashRepo, auditService)
	fileHandler := handler.NewFileHandler(fileRepo, projectRepo, auditRepo, trashRepo, storageMgr, auditService, settingsService, objectDeletionRepo)
	trashHandler := handler.NewTrashHandler(trashRepo, storageMgr, auditService, objectDeletionRepo, logger)
	searchHandler := handler.NewSearchHandler(fileRepo)
	uploadHandler := handler.NewUploadHandler(fileRepo, folderRepo, projectRepo, uploadRepo, storageMgr, auditService, settingsService, authorizer, limitsService, uploadTTL, logger)
	// Every limiter is built here rather than inside the handler that uses it,
	// so the limits live in one place and the handlers stay free of config.
	rl := cfg.RateLimit
	loginAttempts := ratelimit.New(rl.LoginAttempts, rl.LoginWindow)
	resetAttempts := ratelimit.New(rl.PasswordResetRequests, rl.PasswordResetRequestWindow)
	resetCooldown := ratelimit.New(rl.PasswordResets, rl.PasswordResetWindow)
	dropLimiter := ratelimit.New(rl.AnonymousUploads, rl.AnonymousUploadWindow)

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

	shareHandler := handler.NewShareHandler(shareLinkRepo, fileRepo, folderRepo, projectRepo, storageMgr, auditService, settingsService, limitsService, objectDeletionRepo, dropLimiter, logger)
	shareGrantHandler := handler.NewShareGrantHandler(shareGrantRepo, fileRepo, folderRepo, userRepo, groupRepo, auditService).WithRoles(authorizationRepo)
	sharedHandler := handler.NewSharedHandler(shareGrantRepo, fileRepo, folderRepo, projectRepo, storageMgr, auditService, trashRepo, limitsService, settingsService, authorizer, objectDeletionRepo)
	// features.enable_registration decides one thing: whether an identity a
	// provider vouches for but this instance has never seen may create its own
	// account on first sign-in. That is the only self-service way in — there is
	// no password sign-up form, on purpose, because a file server for a named
	// team should not accept accounts from whoever finds the URL.
	// One bucket shared by the JSON login endpoint and the HTML form.
	smtpRepo := repository.NewSMTPRepository(db)
	mailService := service.NewMailService(smtpRepo, storageConfig.Keyring(), cfg.Server.BaseURL, logger)
	defer mailService.Close()

	// One limiter, shared by the JSON endpoint and the HTML form — the same
	// password check behind two doors. Sized from config so an instance that
	// finds itself throttling its own users (see auth.login_attempt_limit) can
	// turn it off without a new binary.

	authHandler := handler.NewAuthHandler(oidcMgr, jwtMgr, userRepo, tokenRepo, auditService, cfg.Server.BaseURL, loginAttempts, resetAttempts, resetCooldown, mailService, logger).
		WithOIDCRegistration(cfg.Features.EnableRegistration)
	defer authHandler.Close()
	userHandler := handler.NewUserHandler(userRepo, cfg.Server.BaseURL, mailService).WithAuditService(auditService)
	groupHandler := handler.NewGroupHandler(groupRepo, userRepo, teamRepo, projectRepo).WithRoles(authorizationRepo)
	roleHandler := handler.NewRoleHandler(authorizationRepo, auditService)
	serviceAccountHandler := handler.NewServiceAccountHandler(userRepo, patRepo)
	patHandler := handler.NewPersonalAccessTokenHandler(patRepo)
	auditHandler := handler.NewAuditHandler(auditRepo)
	smtpHandler := handler.NewSMTPHandler(smtpRepo, userRepo, mailService, auditService)
	settingsHandler := handler.NewSettingsHandler(settingsService, auditService, cfg.SystemInfo(), storageConfig)
	webdavHandler := handler.NewWebDAVHandler(folderRepo, fileRepo, projectRepo, limitsService, trashRepo, storageMgr, auditService, settingsService, authorizer, objectDeletionRepo)

	// ── Background jobs runner (needed by the admin jobs handler too) ─────
	jobRunner := jobs.NewRunner(db.Queries, logger)
	jobHandler := handler.NewJobHandler(jobRunner)

	// ── Middleware ────────────────────────────────────────────────────────
	projectMW := middleware.NewProjectMiddleware(projectRepo, authorizer)
	authMW := middleware.NewAuthMiddleware(jwtMgr, userRepo, patRepo)
	bearerAuth := authMW.Authenticate
	requireAdmin := authMW.RequireAdmin
	webdavAuth := middleware.WebDAVAuth(userRepo, patRepo)

	// ── Router ────────────────────────────────────────────────────────────
	r := chi.NewRouter()
	// Deliberately not chi's RealIP: that one rewrites RemoteAddr from
	// X-Forwarded-For for every request without asking who sent it, so anyone
	// reaching the server directly can forge their own client address.
	r.Use(middleware.RealIP(cfg.Server.TrustedProxies))
	r.Use(chimw.RequestID)
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.RequestBodyLimit(cfg.Server.MaxRequestBodyBytes, cfg.Server.ReadTimeout))
	// Records the client IP and user agent for the audit log. Must run after
	// RealIP so it sees the resolved address.
	r.Use(middleware.RequestInfo)
	// Cookie sessions make every unsafe request forgeable from a same-site
	// sibling origin, which SameSite=Lax does not cover.
	r.Use(middleware.CSRF(cfg.Server.BaseURL))
	r.Use(middleware.Logging(logger))
	r.Use(chimw.Recoverer)

	healthHandler := handler.NewHealthHandler(db, storageMgr, version)
	r.Get("/health", healthHandler.Health)
	r.Get("/health/live", healthHandler.Health)
	r.Get("/health/ready", healthHandler.Readiness)

	if cfg.Features.EnableMetrics {
		metricsPath := cfg.Features.MetricsPath
		if metricsPath == "" {
			metricsPath = "/metrics"
		}
		r.Handle(metricsPath, metrics.Handler())
	}

	// REST API v1
	r.Route("/api/v1", func(r chi.Router) {
		// Public share link endpoints (no auth required)
		r.Route("/s", func(r chi.Router) {
			shareHandler.RegisterPublicRoutes(r)
		})

		r.Route("/auth", func(r chi.Router) {
			authHandler.RegisterRoutes(r)
		})

		// Authenticated routes
		r.Group(func(r chi.Router) {
			r.Use(bearerAuth)

			r.Route("/users", func(r chi.Router) {
				r.Get("/me", userHandler.GetMe)
				r.Get("/search", userHandler.Search)
				r.Group(func(r chi.Router) {
					r.Use(requireAdmin)
					userHandler.RegisterRoutes(r)
				})
			})

			r.Route("/groups", func(r chi.Router) {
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

			r.Route("/service-accounts", func(r chi.Router) {
				r.Use(requireAdmin)
				serviceAccountHandler.RegisterRoutes(r)
			})

			r.Route("/admin/jobs", func(r chi.Router) {
				r.Use(requireAdmin)
				jobHandler.RegisterRoutes(r)
			})

			r.Route("/admin/roles", func(r chi.Router) {
				r.Use(requireAdmin)
				roleHandler.RegisterRoutes(r)
			})

			r.Route("/admin/settings", func(r chi.Router) {
				r.Use(requireAdmin)
				settingsHandler.RegisterRoutes(r)
			})

			// The mail relay. Admin only, like every other /admin route, and
			// separate from the settings JSONB because it holds a sealed
			// secret that must never be returned to a client.
			r.Route("/admin/settings/smtp", func(r chi.Router) {
				r.Use(requireAdmin)
				smtpHandler.RegisterRoutes(r)
			})

			r.Route("/tokens", func(r chi.Router) {
				patHandler.RegisterRoutes(r)
			})

			r.Route("/shared", func(r chi.Router) {
				sharedHandler.RegisterRoutes(r)
			})

			r.Route("/projects", func(r chi.Router) {
				r.Get("/", projectHandler.List)
				r.Post("/", projectHandler.Create)

				r.Route("/{slug}", func(r chi.Router) {
					r.Use(projectMW.LoadProject)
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

					r.Route("/upload", func(r chi.Router) {
						r.Use(projectMW.RequireAction(authorization.ActionFileUpload))
						uploadHandler.RegisterRoutes(r)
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
	r.Route("/dav/{slug}", func(r chi.Router) {
		r.Use(webdavAuth)
		r.Use(projectMW.LoadProject)
		r.HandleFunc("/*", webdavHandler.ServeHTTP)
		r.HandleFunc("/", webdavHandler.ServeHTTP)
	})

	// Server-rendered frontend. Mounted last so it only sees paths the API
	// and WebDAV routes above didn't claim.
	webServer, err := web.NewServer(web.Deps{
		// Shared with the JSON login endpoint: one allowance, two doors.
		LoginAttempts:     loginAttempts,
		Mail:              mailService,
		Logger:            logger,
		BaseURL:           cfg.Server.BaseURL,
		AssetVersion:      assetVersion(logger),
		JWTManager:        jwtMgr,
		UserRepo:          userRepo,
		TokenRepo:         tokenRepo,
		ProjectRepo:       projectRepo,
		MemberRepo:        memberRepo,
		FolderRepo:        folderRepo,
		FileRepo:          fileRepo,
		TrashRepo:         trashRepo,
		PATRepo:           patRepo,
		ShareRepo:         shareGrantRepo,
		LinkRepo:          shareLinkRepo,
		GroupRepo:         groupRepo,
		TeamRepo:          teamRepo,
		AuditRepo:         auditRepo,
		AuthorizationRepo: authorizationRepo,
		JobRunner:         jobRunner,
		Settings:          settingsService,
		Limits:            limitsService,
	})
	if err != nil {
		return fmt.Errorf("failed to initialise frontend: %w", err)
	}
	r.Mount("/", webServer.Routes())

	// ── Background jobs ───────────────────────────────────────────────────
	for _, job := range jobs.CreateDefaultJobs(db.Pool, db.Queries, trashRepo, objectDeletionRepo, settingsService, storageMgr, logger) {
		if err := jobRunner.Register(job); err != nil {
			return fmt.Errorf("failed to register background job %s: %w", job.ID(), err)
		}
	}
	if err := jobRunner.Start(); err != nil {
		return fmt.Errorf("failed to start background jobs: %w", err)
	}
	defer jobRunner.Stop()

	// ── HTTP server ───────────────────────────────────────────────────────
	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)

	readTimeout := cfg.Server.ReadTimeout
	if readTimeout == 0 {
		readTimeout = 30 * time.Second
	}
	idleTimeout := cfg.Server.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = 120 * time.Second
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: readTimeout,
		IdleTimeout:       idleTimeout,
		// Do not set ReadTimeout or WriteTimeout globally. Those deadlines cover
		// the entire body or response and cut off legitimate large uploads and
		// downloads at a fixed wall-clock time. ReadHeaderTimeout protects request
		// headers; middleware applies an absolute deadline to ordinary bodies and
		// renewable idle/minimum-rate deadlines to streaming uploads.
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
	}

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		logger.Info("HTTP server listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server error", "error", err)
			quit <- syscall.SIGTERM
		}
	}()

	sig := <-quit
	logger.Info("shutting down", "signal", sig)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}
	uploadHandler.Wait()

	logger.Info("server stopped")
	return nil
}

// checkProjectBackends refuses to start if any project names a storage backend
// this server has not configured.
func checkProjectBackends(ctx context.Context, db *repository.DB, storageMgr *storage.Manager, logger *slog.Logger) error {
	rows, err := db.Queries.ListProjectStorageBackendSummary(ctx)
	if err != nil {
		return fmt.Errorf("failed to check project storage backends: %w", err)
	}

	var problems []string
	for _, row := range rows {
		backend := model.StorageBackend(row.StorageBackend)
		count := int(row.Count)
		example := row.Example
		if !storageMgr.IsConfigured(backend) {
			problems = append(problems, fmt.Sprintf(
				"%d project(s) use %q (for example %q)", count, backend, example))
		}
	}
	if len(problems) > 0 {
		logger.Error("projects reference storage backends that are not configured",
			"problems", strings.Join(problems, "; "),
			"configured", strings.Join(storageMgr.Configured(), ", "))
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
func assetVersion(logger *slog.Logger) string {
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

// isTerminal reports whether f is attached to something that can render colour.
//
// A stat rather than a dependency: the one thing this needs to know is whether
// the file is a character device, and every unix pipe, file and socket is not.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// bootstrapHandler builds the handler used before configuration is available.
func bootstrapHandler() slog.Handler {
	if isTerminal(os.Stdout) {
		return tint.NewTextHandler(os.Stdout, &tint.Options{
			Level:      slog.LevelInfo,
			TimeFormat: "15:04:05.000",
		})
	}
	return slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
}
