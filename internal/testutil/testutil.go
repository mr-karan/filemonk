package testutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"golang.org/x/crypto/bcrypt"
)

type TestEnv struct {
	T              *testing.T
	DB             *repository.DB
	Router         *chi.Mux
	JWTManager     *auth.JWTManager
	StorageManager *storage.Manager
	Settings       *service.SettingsService
	AuditService   *service.AuditService
	JobRunner      *jobs.Runner
	StoragePath    string
	// UploadHandler is exposed so tests can shorten how long requests wait on
	// a background publication.
	UploadHandler *handler.UploadHandler
	authHandler   *handler.AuthHandler
	mailService   *service.MailService

	UserRepo           *repository.UserRepository
	ProjectRepo        *repository.ProjectRepository
	MemberRepo         *repository.MemberRepository
	FolderRepo         *repository.FolderRepository
	FileRepo           *repository.FileRepository
	TrashRepo          *repository.TrashRepository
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
}

// testBaseURL is the origin the test router considers its own, so CSRF
// behaves as it would in a real deployment.
const testBaseURL = "http://localhost:8080"

func NewTestEnv(t *testing.T) *TestEnv {
	t.Helper()

	connStr := os.Getenv("TEST_DATABASE_URL")
	if connStr == "" {
		connStr = "postgres://filemonk:devpassword@localhost:5432/filemonk_test?sslmode=disable"
	}

	ensureTestDatabase(t, connStr)

	if err := database.RunMigrations(slog.New(slog.DiscardHandler), connStr); err != nil {
		t.Fatalf("Failed to run migrations: %v", err)
	}

	// Only one test process may use this database at a time. Every TestEnv
	// truncates every table, so two concurrent `go test` runs delete each
	// other's rows mid-test: the symptom is a foreign-key violation or a
	// vanished row in a *different* test each run, which reads exactly like a
	// real concurrency bug in the code under test. It has cost three separate
	// investigations already.
	//
	// A session-scoped advisory lock makes the second run wait rather than
	// interleave. It is released when the connection closes, so a killed test
	// binary does not wedge the next one.
	lockTestDatabase(t, connStr)

	ctx := context.Background()
	db, err := repository.NewDB(ctx, connStr, 5)
	if err != nil {
		t.Fatalf("Failed to connect to test database: %v", err)
	}

	cleanDatabase(ctx, db)

	storagePath := t.TempDir()
	storageManager := storage.NewManager(model.StorageBackendLocal)
	localBackend, err := storage.NewLocalBackend(storagePath)
	if err != nil {
		t.Fatalf("Failed to create local storage: %v", err)
	}
	storageManager.RegisterBackend(model.StorageBackendLocal, localBackend)

	userRepo := repository.NewUserRepository(db)
	projectRepo := repository.NewProjectRepository(db)
	memberRepo := repository.NewMemberRepository(db)
	folderRepo := repository.NewFolderRepository(db)
	fileRepo := repository.NewFileRepository(db)
	trashRepo := repository.NewTrashRepository(db)
	objectDeletionRepo := repository.NewObjectDeletionRepository(db)
	groupRepo := repository.NewGroupRepository(db)
	teamRepo := repository.NewTeamRepository(db)
	shareGrantRepo := repository.NewShareGrantRepository(db)
	auditRepo := repository.NewAuditRepository(db)
	patRepo := repository.NewPersonalAccessTokenRepository(db)
	tokenRepo := repository.NewTokenRepository(db)
	uploadRepo := repository.NewIncompleteUploadRepository(db)
	authorizationRepo := repository.NewAuthorizationRepository(db)
	authorizer := authorization.NewEvaluator(authorizationRepo)

	// One bucket shared by the JSON login endpoint and the HTML form.
	loginAttempts := ratelimit.New(10, 5*time.Minute)
	resetAttempts := ratelimit.New(10, 5*time.Minute)
	resetCooldown := ratelimit.New(3, 15*time.Minute)
	dropLimiter := ratelimit.New(30, 10*time.Minute)

	jwtManager := auth.NewJWTManager("test-secret-key-for-testing", 15*time.Minute, 24*time.Hour)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	auditService := service.NewAuditService(auditRepo, logger)

	// No relay is configured in tests, so mail is never sent; the service
	// exists so the reset endpoints have something to ask "can you deliver?".
	testKeyring, _ := service.NewEncryptionKeyring("", "")
	mailService := service.NewMailService(repository.NewSMTPRepository(db), testKeyring, testBaseURL, logger)

	authMiddleware := middleware.NewAuthMiddleware(jwtManager, userRepo, patRepo)
	projectMiddleware := middleware.NewProjectMiddleware(projectRepo, authorizer)

	healthHandler := handler.NewHealthHandler(db, storageManager, "test")
	authHandler := handler.NewAuthHandler(nil, jwtManager, userRepo, tokenRepo, auditService, "http://localhost:8080", loginAttempts, resetAttempts, resetCooldown, mailService, logger)
	userHandler := handler.NewUserHandler(userRepo, testBaseURL, mailService)
	groupHandler := handler.NewGroupHandler(groupRepo, userRepo, teamRepo, projectRepo).WithRoles(authorizationRepo)
	roleHandler := handler.NewRoleHandler(authorizationRepo, auditService)
	projectHandler := handler.NewProjectHandler(projectRepo, userRepo, groupRepo, auditService, storageManager, objectDeletionRepo)
	memberHandler := handler.NewMemberHandler(memberRepo, userRepo, auditService).WithRoles(authorizationRepo)
	folderHandler := handler.NewFolderHandler(folderRepo, fileRepo, trashRepo, auditService)
	trashHandler := handler.NewTrashHandler(trashRepo, auditService, objectDeletionRepo)
	shareGrantHandler := handler.NewShareGrantHandler(shareGrantRepo, fileRepo, folderRepo, userRepo, groupRepo, auditService).WithRoles(authorizationRepo)
	shareLinkRepo := repository.NewShareRepository(db)
	searchHandler := handler.NewSearchHandler(fileRepo)
	auditHandler := handler.NewAuditHandler(auditRepo)
	settingsService, err := service.NewSettingsService(context.Background(), repository.NewSettingsRepository(db))
	if err != nil {
		panic(fmt.Sprintf("failed to init settings service: %v", err))
	}
	userRepo.WithEmailPolicy(settingsService.EmailPolicy())
	fileHandler := handler.NewFileHandler(fileRepo, projectRepo, auditRepo, trashRepo, storageManager, auditService, settingsService, objectDeletionRepo)
	limitsService := service.NewLimitsService(projectRepo, folderRepo, settingsService, logger)
	webdavHandler := handler.NewWebDAVHandler(folderRepo, fileRepo, projectRepo, limitsService, trashRepo, storageManager, auditService, settingsService, authorizer, objectDeletionRepo)
	shareHandler := handler.NewShareHandler(shareLinkRepo, fileRepo, folderRepo, projectRepo, storageManager, auditService, settingsService, limitsService, objectDeletionRepo, dropLimiter, logger)
	sharedHandler := handler.NewSharedHandler(shareGrantRepo, fileRepo, folderRepo, projectRepo, storageManager, auditService, trashRepo, limitsService, settingsService, authorizer, objectDeletionRepo)
	uploadHandler := handler.NewUploadHandler(fileRepo, folderRepo, projectRepo, uploadRepo, storageManager, auditService, settingsService, authorizer, limitsService, 24*time.Hour, logger)
	patHandler := handler.NewPersonalAccessTokenHandler(patRepo)
	serviceAccountHandler := handler.NewServiceAccountHandler(userRepo, patRepo)

	jobRunner := jobs.NewRunner(db.Queries, logger)
	jobHandler := handler.NewJobHandler(jobRunner)
	smtpHandler := handler.NewSMTPHandler(repository.NewSMTPRepository(db), userRepo, mailService, auditService)

	r := chi.NewRouter()
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.RequestBodyLimit(1<<20, 30*time.Second))
	r.Use(middleware.RequestInfo)
	// Mounted as main.go mounts it. Without this the test router proved nothing
	// about CSRF, which is how a fail-open bug in it went unnoticed.
	r.Use(middleware.CSRF(testBaseURL))

	r.Get("/health", healthHandler.Health)
	r.Get("/health/ready", healthHandler.Readiness)

	// WebDAV, mounted as main.go mounts it. Without this the test router
	// proved nothing about it, which is how a missing quota check on the PUT
	// path went unnoticed.
	r.Route("/dav/{slug}", func(r chi.Router) {
		r.Use(middleware.WebDAVAuth(userRepo, patRepo))
		r.Use(projectMiddleware.LoadProject)
		r.HandleFunc("/*", webdavHandler.ServeHTTP)
		r.HandleFunc("/", webdavHandler.ServeHTTP)
	})

	r.Route("/api/v1", func(r chi.Router) {
		// Public share-link endpoints, unauthenticated, exactly as main.go
		// mounts them.
		r.Route("/s", func(r chi.Router) {
			shareHandler.RegisterPublicRoutes(r)
		})

		r.Route("/auth", func(r chi.Router) {
			authHandler.RegisterRoutes(r)
		})

		r.Group(func(r chi.Router) {
			r.Use(authMiddleware.Authenticate)

			r.Route("/users", func(r chi.Router) {
				r.Get("/me", userHandler.GetMe)
				r.Get("/search", userHandler.Search)
				r.Group(func(r chi.Router) {
					r.Use(authMiddleware.RequireAdmin)
					userHandler.RegisterRoutes(r)
				})
			})

			r.Route("/tokens", func(r chi.Router) {
				patHandler.RegisterRoutes(r)
			})

			r.Route("/groups", func(r chi.Router) {
				r.Get("/", groupHandler.List)
				r.Get("/{id}", groupHandler.Get)
				r.Get("/{id}/members", groupHandler.ListMembers)
				r.Group(func(r chi.Router) {
					r.Use(authMiddleware.RequireAdmin)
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
				r.Use(authMiddleware.RequireAdmin)
				serviceAccountHandler.RegisterRoutes(r)
			})

			r.Route("/admin/jobs", func(r chi.Router) {
				r.Use(authMiddleware.RequireAdmin)
				jobHandler.RegisterRoutes(r)
			})

			r.Route("/admin/roles", func(r chi.Router) {
				r.Use(authMiddleware.RequireAdmin)
				roleHandler.RegisterRoutes(r)
			})

			r.Route("/admin/settings/smtp", func(r chi.Router) {
				r.Use(authMiddleware.RequireAdmin)
				smtpHandler.RegisterRoutes(r)
			})

			r.Route("/shared", func(r chi.Router) {
				sharedHandler.RegisterRoutes(r)
			})

			r.Route("/projects", func(r chi.Router) {
				r.Get("/", projectHandler.List)
				r.Post("/", projectHandler.Create)

				r.Route("/{slug}", func(r chi.Router) {
					r.Use(projectMiddleware.LoadProject)
					r.Get("/", projectHandler.Get)

					r.Group(func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionProjectUpdate))
						r.Patch("/", projectHandler.Update)
					})

					r.Group(func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionProjectDelete))
						r.Delete("/", projectHandler.Delete)
					})

					r.Route("/members", func(r chi.Router) {
						r.With(projectMiddleware.RequireAction(authorization.ActionMemberRead)).Get("/", memberHandler.List)
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionMemberManage))
							r.Post("/", memberHandler.Add)
							r.Patch("/{user_id}", memberHandler.UpdateRole)
							r.Delete("/{user_id}", memberHandler.Remove)
						})
					})

					r.Route("/folders", func(r chi.Router) {
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderRead)).Get("/", folderHandler.ListRoot)
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderRead)).Get("/tree", folderHandler.GetTree)
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderRead)).Get("/{id}", folderHandler.Get)
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionFolderCreate))
							r.Post("/", folderHandler.Create)
						})
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderRename)).Patch("/{id}/name", folderHandler.Rename)
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderMove)).Patch("/{id}/move", folderHandler.Move)
						r.With(projectMiddleware.RequireAction(authorization.ActionFolderRetentionEdit)).Patch("/{id}/retention", folderHandler.UpdateRetention)
						r.With(
							projectMiddleware.RequireAction(authorization.ActionFolderRename),
							projectMiddleware.RequireAction(authorization.ActionFolderMove),
							projectMiddleware.RequireAction(authorization.ActionFolderRetentionEdit),
						).Patch("/{id}", folderHandler.Update)
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionFolderDelete))
							r.Delete("/{id}", folderHandler.Delete)
						})
					})

					r.Route("/files", func(r chi.Router) {
						r.With(projectMiddleware.RequireAction(authorization.ActionFileRead)).Get("/{id}", fileHandler.Get)
						r.With(projectMiddleware.RequireAction(authorization.ActionFileRead)).Get("/{id}/revisions", fileHandler.Revisions)
						r.With(projectMiddleware.RequireAction(authorization.ActionFileDownload)).Get("/{id}/revisions/{revisionID}/download", fileHandler.DownloadRevision)
						r.With(projectMiddleware.RequireAction(authorization.ActionFileUpload), projectMiddleware.RequireAction(authorization.ActionFileDelete)).Post("/{id}/revisions/{revisionID}/restore", fileHandler.RestoreRevision)
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionAuditRead))
							r.Get("/{id}/activity", fileHandler.Activity)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionFileDownload))
							r.Get("/{id}/download", fileHandler.Download)
						})
						r.With(projectMiddleware.RequireAction(authorization.ActionFileRename)).Patch("/{id}/name", fileHandler.Rename)
						r.With(projectMiddleware.RequireAction(authorization.ActionFileMove)).Patch("/{id}/move", fileHandler.Move)
						r.With(projectMiddleware.RequireAction(authorization.ActionFileMetadataEdit)).Patch("/{id}/metadata", fileHandler.UpdateMetadata)
						r.With(
							projectMiddleware.RequireAction(authorization.ActionFileRename),
							projectMiddleware.RequireAction(authorization.ActionFileMove),
							projectMiddleware.RequireAction(authorization.ActionFileMetadataEdit),
						).Patch("/{id}", fileHandler.Update)
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionFileDelete))
							r.Delete("/{id}", fileHandler.Delete)
						})
					})

					r.Route("/upload", func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionFileUpload))
						uploadHandler.RegisterRoutes(r)
					})

					r.Route("/share-links", func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionShareManage))
						shareHandler.RegisterProjectRoutes(r)
					})

					r.Route("/shares", func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionShareManage))
						r.Get("/", shareGrantHandler.List)
						r.Post("/", shareGrantHandler.Create)
						r.Delete("/{id}", shareGrantHandler.Delete)
					})

					// Trash, gated as main.go gates it: viewing is a read,
					// restoring is a delete-level act, purging is admin-only.
					r.Route("/trash", func(r chi.Router) {
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionTrashRead))
							r.Get("/", trashHandler.List)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionTrashRestore))
							r.Post("/{id}/restore", trashHandler.Restore)
						})
						r.Group(func(r chi.Router) {
							r.Use(projectMiddleware.RequireAction(authorization.ActionTrashPurge))
							r.Delete("/{id}", trashHandler.Purge)
						})
					})

					r.With(
						projectMiddleware.RequireAction(authorization.ActionFolderRead),
						projectMiddleware.RequireAction(authorization.ActionFileRead),
					).Get("/search", searchHandler.Search)

					r.Route("/audit", func(r chi.Router) {
						r.Use(projectMiddleware.RequireAction(authorization.ActionAuditRead))
						auditHandler.RegisterRoutes(r)
					})
				})
			})
		})
	})

	return &TestEnv{
		T:                  t,
		DB:                 db,
		Router:             r,
		JWTManager:         jwtManager,
		StorageManager:     storageManager,
		Settings:           settingsService,
		AuditService:       auditService,
		UploadHandler:      uploadHandler,
		authHandler:        authHandler,
		mailService:        mailService,
		JobRunner:          jobRunner,
		StoragePath:        storagePath,
		UserRepo:           userRepo,
		ProjectRepo:        projectRepo,
		MemberRepo:         memberRepo,
		FolderRepo:         folderRepo,
		FileRepo:           fileRepo,
		TrashRepo:          trashRepo,
		ObjectDeletionRepo: objectDeletionRepo,
		GroupRepo:          groupRepo,
		TeamRepo:           teamRepo,
		ShareGrantRepo:     shareGrantRepo,
		ShareLinkRepo:      shareLinkRepo,
		AuditRepo:          auditRepo,
		AuthorizationRepo:  authorizationRepo,
		Authorizer:         authorizer,
		UploadRepo:         uploadRepo,
		PATRepo:            patRepo,
		TokenRepo:          tokenRepo,
	}
}

func (e *TestEnv) Close() {
	e.authHandler.Close()
	e.mailService.Close()
	if e.DB != nil {
		e.DB.Close()
	}
}

// cleanDatabase resets every table a test can touch.
//
// background_jobs and job_runs are included because a job lease outlives the
// test that took it: a run that ends without releasing leaves the row claimed
// for the lease duration, and the next test — or the next invocation of the
// whole binary — silently cannot run that job. A test that cannot run the code
// it is testing passes for the wrong reason.
func cleanDatabase(ctx context.Context, db *repository.DB) {
	_, _ = db.Pool.Exec(ctx, `TRUNCATE TABLE 
		incomplete_uploads, share_grants, share_links,
		files, folders, project_members, projects,
		group_members, groups, personal_access_tokens,
		refresh_tokens, audit_logs, users,
		job_runs, background_jobs, reconciliation_cursors, pending_object_deletions
		RESTART IDENTITY CASCADE`)
	_, _ = db.Pool.Exec(ctx, `DELETE FROM rbac_roles WHERE is_builtin = FALSE`)
}

func (e *TestEnv) CreateUser(email, name string, isAdmin bool) *model.User {
	e.T.Helper()
	ctx := context.Background()

	passwordHash, _ := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.DefaultCost)
	hashStr := string(passwordHash)

	user := &model.User{
		ID:           repository.NewUUID(),
		Email:        email,
		Name:         name,
		PasswordHash: hashStr,
		IsAdmin:      isAdmin,
	}

	err := e.UserRepo.Create(ctx, user)
	if err != nil {
		e.T.Fatalf("Failed to create user: %v", err)
	}

	return user
}

func (e *TestEnv) CreateProject(owner *model.User, name, slug string) *model.Project {
	e.T.Helper()
	ctx := context.Background()

	project := &model.Project{
		ID:             repository.NewUUID(),
		Name:           name,
		Slug:           slug,
		OwnerID:        owner.ID,
		StorageBackend: model.StorageBackendLocal,
	}

	if err := e.ProjectRepo.CreateWithOwnerSetup(ctx, project); err != nil {
		e.T.Fatalf("Failed to create project: %v", err)
	}

	return project
}

func (e *TestEnv) AddMember(projectID, userID uuid.UUID, role model.Role) {
	e.T.Helper()
	ctx := context.Background()

	roleID := e.projectRoleID(ctx, role)
	if err := e.MemberRepo.AddWithRoleID(ctx, &model.ProjectMember{
		ProjectID: projectID,
		UserID:    userID,
	}, roleID); err != nil {
		e.T.Fatalf("Failed to add member: %v", err)
	}
}

func (e *TestEnv) GrantTeamAccess(projectID, groupID uuid.UUID, role model.Role) {
	e.T.Helper()
	ctx := context.Background()

	roleID := e.projectRoleID(ctx, role)
	if err := e.TeamRepo.GrantAccessWithRoleID(ctx, groupID, projectID, roleID); err != nil {
		e.T.Fatalf("Failed to grant team access: %v", err)
	}
}

func (e *TestEnv) projectRoleID(ctx context.Context, role model.Role) uuid.UUID {
	e.T.Helper()

	definition, err := e.AuthorizationRepo.GetRoleByScopeAndSlug(ctx, string(authorization.ScopeProject), string(role))
	if err != nil || definition == nil {
		e.T.Fatalf("Failed to find project role %q: %v", role, err)
	}
	return definition.ID
}

func (e *TestEnv) CreateFolder(project *model.Project, createdBy *model.User, name string, parentID *uuid.UUID) *model.Folder {
	e.T.Helper()
	ctx := context.Background()

	path := "/" + name
	if parentID != nil {
		parent, _ := e.FolderRepo.GetByID(ctx, *parentID)
		if parent != nil {
			if parent.Path == "/" {
				path = "/" + name
			} else {
				path = parent.Path + "/" + name
			}
		}
	}

	folder := &model.Folder{
		ID:        repository.NewUUID(),
		ProjectID: project.ID,
		ParentID:  parentID,
		Name:      name,
		Path:      path,
		CreatedBy: createdBy.ID,
	}

	err := e.FolderRepo.Create(ctx, folder)
	if err != nil {
		e.T.Fatalf("Failed to create folder: %v", err)
	}

	return folder
}

func (e *TestEnv) CreateFile(folder *model.Folder, uploadedBy *model.User, name string, content []byte) *model.File {
	e.T.Helper()
	ctx := context.Background()

	project, err := e.ProjectRepo.GetByID(ctx, folder.ProjectID)
	if err != nil || project == nil {
		e.T.Fatalf("Failed to find the file's project: %v", err)
	}

	storageKey := fmt.Sprintf("%s/%s/%s", project.ID, folder.ID, name)

	file := &model.File{
		ID:         repository.NewUUID(),
		FolderID:   folder.ID,
		Name:       name,
		SizeBytes:  int64(len(content)),
		MimeType:   "application/octet-stream",
		StorageKey: storageKey,
		// A real digest of the real bytes. It used to be the literal string
		// "test-checksum", which was harmless while nothing compared checksums
		// to objects — and became a fixture that reports every test file as
		// corrupt the moment the reconciler started verifying them.
		ChecksumSHA256: func() string {
			sum := sha256.Sum256(content)
			return hex.EncodeToString(sum[:])
		}(),
		UploadedBy: uploadedBy.ID,
	}

	// Through the same chokepoint production uses, so a test fixture cannot
	// create a file that the quota would have refused.
	if err := e.PublishFile(ctx, project, file, bytes.NewReader(content)); err != nil {
		e.T.Fatalf("Failed to create file: %v", err)
	}

	return file
}

func (e *TestEnv) PublishFile(ctx context.Context, project *model.Project, file *model.File, content io.Reader) error {
	backend := e.StorageManager.GetBackend(project.StorageBackend)
	if backend == nil {
		return fmt.Errorf("test storage backend %q is unavailable", project.StorageBackend)
	}
	if err := e.ObjectDeletionRepo.Enqueue(ctx, project.StorageBackend, []string{file.StorageKey}); err != nil {
		return err
	}

	if err := backend.Put(ctx, file.StorageKey, content, file.SizeBytes, file.MimeType); err != nil {
		return fmt.Errorf("store test file: %w", err)
	}
	return e.ProjectRepo.CreateFileWithinQuotaChecked(ctx, project.ID, file, e.FileRepo, nil)
}

func (e *TestEnv) CreateGroup(createdBy *model.User, name string) *model.Group {
	e.T.Helper()
	ctx := context.Background()

	group := &model.Group{
		ID:        repository.NewUUID(),
		Name:      name,
		CreatedBy: createdBy.ID,
	}

	err := e.GroupRepo.Create(ctx, group)
	if err != nil {
		e.T.Fatalf("Failed to create group: %v", err)
	}

	return group
}

func (e *TestEnv) AddGroupMember(groupID, userID uuid.UUID) {
	e.T.Helper()
	ctx := context.Background()

	err := e.GroupRepo.AddMember(ctx, groupID, userID)
	if err != nil {
		e.T.Fatalf("Failed to add group member: %v", err)
	}
}

func (e *TestEnv) GetToken(user *model.User) string {
	e.T.Helper()

	token, err := e.JWTManager.GenerateAccessToken(user)
	if err != nil {
		e.T.Fatalf("Failed to generate token: %v", err)
	}

	return token
}

func (e *TestEnv) Request(method, path string, body interface{}, token string) *httptest.ResponseRecorder {
	e.T.Helper()

	var bodyReader io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			e.T.Fatalf("Failed to marshal body: %v", err)
		}
		bodyReader = bytes.NewReader(jsonBody)
	}

	req := httptest.NewRequest(method, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rr := httptest.NewRecorder()
	e.Router.ServeHTTP(rr, req)

	return rr
}

func (e *TestEnv) AssertStatus(rr *httptest.ResponseRecorder, expected int) {
	e.T.Helper()
	if rr.Code != expected {
		e.T.Errorf("Expected status %d, got %d. Body: %s", expected, rr.Code, rr.Body.String())
	}
}

func (e *TestEnv) ParseResponse(rr *httptest.ResponseRecorder) map[string]interface{} {
	e.T.Helper()

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		e.T.Fatalf("Failed to parse response: %v", err)
	}

	return resp
}

func (e *TestEnv) GetRootFolder(project *model.Project) *model.Folder {
	e.T.Helper()
	ctx := context.Background()

	folder, err := e.FolderRepo.GetRootFolder(ctx, project.ID, project.OwnerID)
	if err != nil {
		e.T.Fatalf("Failed to get root folder: %v", err)
	}

	return folder
}

// testDBLock is held for the lifetime of the test process, not per TestEnv:
// acquiring it once and keeping it is what serializes whole runs against each
// other.
var (
	testDBLockOnce sync.Once

	// testDBLockConn holds the advisory-lock connection open. Without a
	// reachable reference the GC's finalizer closes the socket and silently
	// drops the lock between test binaries.
	testDBLockConn *pgx.Conn
)

// lockTestDatabaseKey is an arbitrary constant; only its uniqueness matters.
const lockTestDatabaseKey = 918273

func lockTestDatabase(t *testing.T, connStr string) {
	t.Helper()

	testDBLockOnce.Do(func() {
		ctx := context.Background()

		conn, err := pgx.Connect(ctx, connStr)
		if err != nil {
			t.Fatalf("Failed to connect for the test lock: %v", err)
		}

		// Blocks until any other test process lets go.
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockTestDatabaseKey); err != nil {
			t.Fatalf("Failed to lock the test database: %v", err)
		}

		testDBLockConn = conn
	})
	if testDBLockConn == nil {
		t.Fatal("test database lock connection was not initialized")
	}
}

// ensureTestDatabase creates the test database if it is not there.
//
// It gets destroyed regularly — `docker compose down -v` takes it with the
// volume — and the failure that follows is a wall of "database does not exist"
// across every test, which reads like something broke rather than like a
// missing setup step. Creating it is cheap and idempotent.
func ensureTestDatabase(t *testing.T, connStr string) {
	t.Helper()

	ctx := context.Background()

	if conn, err := pgx.Connect(ctx, connStr); err == nil {
		_ = conn.Close(ctx) // the probe only asked whether the server answered
		return
	}

	u, err := url.Parse(connStr)
	if err != nil {
		t.Fatalf("Failed to parse the test database URL: %v", err)
	}

	name := strings.TrimPrefix(u.Path, "/")
	if name == "" {
		t.Fatal("The test database URL has no database name")
	}

	// Connect to the maintenance database to issue the CREATE.
	admin := *u
	admin.Path = "/postgres"

	conn, err := pgx.Connect(ctx, admin.String())
	if err != nil {
		t.Fatalf("Failed to connect to create %q: %v", name, err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// Quoted, because the name comes from configuration.
	if _, err := conn.Exec(ctx, `CREATE DATABASE "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
		// A parallel test process may have won the race; that is fine.
		if c, connErr := pgx.Connect(ctx, connStr); connErr == nil {
			_ = c.Close(ctx) // the winner is already connected; closing ours is cleanup
			return
		}
		t.Fatalf("Failed to create the test database %q: %v", name, err)
	}
}

// DrainObjectDeletions runs the object reaper over everything queued, without
// waiting out the grace period.
//
// Purging no longer deletes bytes; it queues them, and the object reaper
// removes them once repository.ObjectDeletionGrace has passed — which is what
// keeps a backup's object copy consistent with a dump taken before the purge.
// A test that wants to assert the bytes are gone has to stand in for the two
// hours in between, so this backdates the queue and runs the job.
func (e *TestEnv) DrainObjectDeletions(t *testing.T) {
	t.Helper()

	ctx := context.Background()
	if _, err := e.DB.Pool.Exec(ctx,
		`UPDATE pending_object_deletions SET delete_after = NOW() - INTERVAL '1 minute'`,
	); err != nil {
		t.Fatalf("failed to make queued deletions due: %v", err)
	}

	reaper := jobs.NewObjectReaperJob(e.ObjectDeletionRepo, e.StorageManager,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := reaper.Run(ctx); err != nil {
		t.Fatalf("the object reaper failed: %v", err)
	}
}
