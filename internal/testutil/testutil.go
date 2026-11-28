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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"golang.org/x/crypto/bcrypt"
)

type TestEnv struct {
	*app.Application
	T           *testing.T
	StoragePath string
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
	storagePath := t.TempDir()
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatalf("Failed to load default config: %v", err)
	}
	cfg.Database.URL = connStr
	cfg.Database.MaxConns = 5
	cfg.Database.AutoMigrate = true
	cfg.Server.BaseURL = testBaseURL
	cfg.Auth.JWTSecret = "test-secret-key-for-testing-only"
	cfg.Storage.Local.RootDir = storagePath

	logger := slog.New(slog.DiscardHandler)
	db, err := app.OpenDatabase(ctx, cfg.Database, logger)
	if err != nil {
		t.Fatalf("Failed to prepare test database: %v", err)
	}
	if err := cleanDatabase(ctx, db); err != nil {
		db.Close()
		t.Fatalf("Failed to reset test database: %v", err)
	}

	application, err := app.New(ctx, cfg, db, app.Options{Logger: logger, Version: "test", ManualJobs: true})
	if err != nil {
		t.Fatalf("Failed to initialize application: %v", err)
	}
	t.Cleanup(application.Close)
	return &TestEnv{Application: application, T: t, StoragePath: storagePath}
}

// cleanDatabase resets every table a test can touch.
//
// background_jobs and job_runs are included because a job lease outlives the
// test that took it: a run that ends without releasing leaves the row claimed
// for the lease duration, and the next test — or the next invocation of the
// whole binary — silently cannot run that job. A test that cannot run the code
// it is testing passes for the wrong reason.
func cleanDatabase(ctx context.Context, db *repository.DB) error {
	if _, err := db.Pool.Exec(ctx, `TRUNCATE TABLE
		incomplete_uploads, share_grants, share_links,
		files, folders, project_members, projects,
		group_members, groups, personal_access_tokens,
		refresh_tokens, audit_logs, users,
		job_runs, background_jobs, reconciliation_cursors, pending_object_deletions
		RESTART IDENTITY CASCADE`); err != nil {
		return fmt.Errorf("truncate mutable tables: %w", err)
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM rbac_roles WHERE is_builtin = FALSE`); err != nil {
		return fmt.Errorf("remove custom roles: %w", err)
	}
	return nil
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

// CreateShareGrant resolves the fixture's role before using the production write.
func (e *TestEnv) CreateShareGrant(ctx context.Context, grant *model.ShareGrant) error {
	role, err := e.AuthorizationRepo.GetRoleByScopeAndSlug(ctx, "share", string(grant.Role))
	if err != nil {
		return err
	}
	if role == nil {
		return repository.ErrRoleNotFound
	}
	grant.RoleID, grant.Role, grant.RoleName = role.ID, model.Role(role.Slug), role.DisplayName
	return e.ShareGrantRepo.CreateBatch(ctx, []*model.ShareGrant{grant})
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
		parent, _ := e.Tree.GetFolder(ctx, *parentID)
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

	err := e.Tree.CreateFolder(ctx, folder, nil)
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
	return e.Tree.CreateFileWithinQuota(ctx, project.ID, file, nil)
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

	folder, err := e.Tree.GetRootFolder(ctx, project.ID, project.OwnerID)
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
// removes them once the deletion grace has passed — which is what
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
