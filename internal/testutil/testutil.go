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
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

type TestEnv struct {
	*app.Application
	T           *testing.T
	DatabaseURL string
	StoragePath string
}

// testBaseURL is the origin the test router considers its own, so CSRF
// behaves as it would in a real deployment.
const testBaseURL = "http://localhost:8080"

// NewTestEnv starts the application on an empty database of its own.
//
// A top-level test that calls it runs in parallel with the others. A test that
// measures the whole process calls Serial first. Subtests that each create an
// environment do not run in parallel by themselves; their parent calls
// t.Parallel.
func NewTestEnv(t *testing.T, configure ...func(*config.Config)) *TestEnv {
	t.Helper()

	if _, done := scheduled.LoadOrStore(t, true); !done && !strings.Contains(t.Name(), "/") {
		t.Parallel()
	}
	connStr := acquireDatabase(t)

	ctx := context.Background()
	storagePath := t.TempDir()
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatalf("Failed to load default config: %v", err)
	}
	cfg.Database.URL = connStr
	cfg.Database.MaxConns = 5
	cfg.Database.AutoMigrate = false // acquireDatabase already did
	cfg.Server.BaseURL = testBaseURL
	cfg.Auth.JWTSecret = "test-secret-key-for-testing-only"
	cfg.Storage.Local.RootDir = storagePath
	for _, apply := range configure {
		apply(cfg)
	}

	logger := slog.New(slog.DiscardHandler)
	db, err := app.OpenDatabase(ctx, cfg.Database, logger)
	if err != nil {
		t.Fatalf("Failed to prepare test database: %v", err)
	}
	if err := cleanDatabase(ctx, db); err != nil {
		db.Close()
		t.Fatalf("Failed to reset test database: %v", err)
	}

	application, err := app.New(ctx, cfg, db, app.Options{Logger: logger, Version: "test", ManualJobs: true, AppDocuments: appDocuments{}})
	if err != nil {
		t.Fatalf("Failed to initialize application: %v", err)
	}
	t.Cleanup(application.Close)
	return &TestEnv{Application: application, T: t, DatabaseURL: connStr, StoragePath: storagePath}
}

// scheduled holds the tests that NewTestEnv must not mark as parallel, either
// because it already has or because they called Serial.
var scheduled sync.Map

// Serial keeps a test that uses NewTestEnv from running alongside others. It
// is for tests that read process-wide state, such as memory statistics.
func Serial(t *testing.T) { scheduled.Store(t, true) }

// background_jobs and job_runs are included because a job lease outlives the
// test that took it: a run that ends without releasing leaves the row claimed
// for the lease duration, and the next test — or the next invocation of the
// whole binary — silently cannot run that job. A test that cannot run the code
// it is testing passes for the wrong reason.
func cleanDatabase(ctx context.Context, db *repository.DB) error {
	if _, err := db.Pool.Exec(ctx, `TRUNCATE TABLE
		incomplete_uploads, share_grants, share_links,
		files, folders, project_members, projects, personal_workspace_history,
		group_members, groups, personal_access_tokens,
		refresh_tokens, audit_logs, users,
		job_runs, background_jobs, reconciliation_cursors, pending_object_deletions,
		settings, smtp_config, storage_locations, storage_credentials
		RESTART IDENTITY CASCADE`); err != nil {
		return fmt.Errorf("truncate mutable tables: %w", err)
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM rbac_roles WHERE is_builtin = FALSE`); err != nil {
		return fmt.Errorf("remove custom roles: %w", err)
	}
	return nil
}

// userPasswordHash is what CreateUser stores for "password123". The minimum
// cost keeps hashing, which the race detector slows further, out of tests that
// only need an account.
var userPasswordHash = sync.OnceValue(func() string {
	hash, err := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	return string(hash)
})

func (e *TestEnv) CreateUser(email, name string, isAdmin bool) *model.User {
	e.T.Helper()
	ctx := context.Background()

	user := &model.User{
		ID:           repository.NewUUID(),
		Email:        email,
		Name:         name,
		PasswordHash: userPasswordHash(),
		IsAdmin:      isAdmin,
	}

	err := e.UserRepo.Create(ctx, user, nil)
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

	if err := e.ProjectRepo.CreateWithOwnerSetup(ctx, project, nil); err != nil {
		e.T.Fatalf("Failed to create project: %v", err)
	}

	return project
}

func (e *TestEnv) CreateShareGrant(ctx context.Context, grant *model.ShareGrant) error {
	role, err := e.AuthorizationRepo.GetRoleByScopeAndSlug(ctx, "share", string(grant.Role))
	if err != nil {
		return err
	}
	if role == nil {
		return repository.ErrRoleNotFound
	}
	grant.RoleID, grant.Role, grant.RoleName = role.ID, model.Role(role.Slug), role.DisplayName
	return e.ShareGrantRepo.CreateBatch(ctx, []*model.ShareGrant{grant}, nil)
}

func (e *TestEnv) AddMember(projectID, userID uuid.UUID, role model.Role) {
	e.T.Helper()
	ctx := context.Background()

	roleID := e.projectRoleID(ctx, role)
	if err := e.MemberRepo.AddWithRoleID(ctx, &model.ProjectMember{
		ProjectID: projectID,
		UserID:    userID,
	}, roleID, nil); err != nil {
		e.T.Fatalf("Failed to add member: %v", err)
	}
}

func (e *TestEnv) GrantTeamAccess(projectID, groupID uuid.UUID, role model.Role) {
	e.T.Helper()
	ctx := context.Background()

	roleID := e.projectRoleID(ctx, role)
	if err := e.TeamRepo.GrantAccessWithRoleID(ctx, groupID, projectID, roleID, nil); err != nil {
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

	if parentID == nil {
		root := e.GetRootFolder(project)
		parentID = &root.ID
	}

	folder := &model.Folder{
		ID:        repository.NewUUID(),
		ProjectID: project.ID,
		ParentID:  parentID,
		Name:      name,
		CreatedBy: createdBy.ID,
	}

	err := e.Tree.CreateFolder(ctx, folder, AllowFolderMutation, nil)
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

	storageKey := storage.NewObjectKey(project.ID)

	file := &model.File{
		ID:         repository.NewUUID(),
		FolderID:   folder.ID,
		Name:       name,
		SizeBytes:  int64(len(content)),
		MimeType:   "application/octet-stream",
		StorageKey: storageKey,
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
	return e.Tree.CreateFileWithinQuota(ctx, project.ID, file, AllowFolderMutation)
}

func (e *TestEnv) CreateGroup(createdBy *model.User, name string) *model.Group {
	e.T.Helper()
	ctx := context.Background()

	group := &model.Group{
		ID:        repository.NewUUID(),
		Name:      name,
		CreatedBy: createdBy.ID,
	}

	err := e.GroupRepo.Create(ctx, group, nil)
	if err != nil {
		e.T.Fatalf("Failed to create group: %v", err)
	}

	return group
}

func (e *TestEnv) AddGroupMember(groupID, userID uuid.UUID) {
	e.T.Helper()
	ctx := context.Background()

	err := e.GroupRepo.AddMember(ctx, groupID, userID, nil)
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

// DrainObjectDeletions lets tests assert that bytes are gone without waiting
// for the grace period that keeps object backups consistent with earlier
// database dumps.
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
