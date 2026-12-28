package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestInstanceAdminFollowsSharedGrant(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("grant-owner@example.com", "Owner", false)
	admin := env.CreateUser("grant-admin@example.com", "Admin", true)
	project := env.CreateProject(owner, "Shared Grant", "shared-grant")
	folder := env.CreateFolder(project, owner, "Shared", nil)
	err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: admin.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	principal := authorization.PrincipalFromUser(admin)
	resource := authorization.FolderResource(project.ID, folder.ID)
	if _, err := env.Authorizer.ReadSharedFolder(t.Context(), principal, resource); err != nil {
		t.Fatalf("read shared folder: %v", err)
	}
	if err := env.Authorizer.Require(t.Context(), principal, authorization.ActionFolderRename, resource); err != nil {
		t.Fatalf("rename from project scope: %v", err)
	}
	if _, err := env.Authorizer.RequireShared(t.Context(), principal, resource, authorization.ActionFolderRename); !authorization.IsDenied(err) {
		t.Fatalf("viewer grant allowed rename from shared scope: %v", err)
	}
}

func TestBearerPATLookupFailureReturnsServerError(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("pat-outage@example.com", "PAT user", false)
	_, raw, err := env.PATRepo.Create(t.Context(), user.ID, "automation", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	db := closedPlatformDB(t, env)
	a := middleware.NewAuthenticator(env.JWTManager, env.UserRepo, repository.NewPersonalAccessTokenRepository(db), nil, env.TokenRepo, "http://localhost")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	res := httptest.NewRecorder()
	a.Authenticate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request authenticated when PAT storage was unavailable")
	})).ServeHTTP(res, req)

	if res.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", res.Code)
	}
}

func TestSessionLookupFailureLeavesRefreshTokenUsable(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("session-outage@example.com", "Session user", false)
	raw, expiry, err := env.JWTManager.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.TokenRepo.Create(t.Context(), user.ID, raw, expiry, nil); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: middleware.RefreshCookie, Value: raw})
	a := middleware.NewAuthenticator(env.JWTManager, repository.NewUserRepository(closedPlatformDB(t, env), nil), nil, nil, env.TokenRepo, "http://localhost")
	res := httptest.NewRecorder()
	a.SessionAuth(false)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request authenticated when account storage was unavailable")
	})).ServeHTTP(res, req)

	for _, cookie := range res.Result().Cookies() {
		if cookie.MaxAge < 0 {
			t.Errorf("account lookup failure cleared cookie %s", cookie.Name)
		}
	}
	if res.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", res.Code)
	}
	retry := httptest.NewRecorder()
	env.Router.ServeHTTP(retry, req)
	if retry.Code != http.StatusOK {
		t.Errorf("browser could not retry with its original refresh cookie: %d", retry.Code)
	}
}

func closedPlatformDB(t *testing.T, env *testutil.TestEnv) *repository.DB {
	t.Helper()
	db, err := repository.NewDB(t.Context(), env.DatabaseURL, 1)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return db
}

func TestLocalStorageSeedPersistsAbsoluteRoot(t *testing.T) {
	env := testutil.NewTestEnv(t)
	if _, err := env.DB.Pool.Exec(t.Context(), "DELETE FROM storage_locations"); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(t.TempDir(), "objects")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, want)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Storage.Local.RootDir = relative
	repo := repository.NewStorageLocationRepository(env.DB)
	if _, err := service.NewStorageConfigService(t.Context(), repo, nil, cfg.Storage, service.OpenLiveStorageBackend, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	location, err := repo.GetActiveByType(t.Context(), model.StorageBackendLocal)
	if err != nil {
		t.Fatal(err)
	}
	if location.Root != want {
		t.Errorf("persisted root = %q, want %q", location.Root, want)
	}
}

func TestSMTPPasswordSurvivesRemovingPreviousKey(t *testing.T) {
	env := testutil.NewTestEnv(t)
	logger := slog.New(slog.DiscardHandler)
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.URL = env.DatabaseURL
	cfg.Storage.Local.RootDir = env.StoragePath
	cfg.Settings.EncryptionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	cfg.Settings.PreviousEncryptionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))

	oldKey, err := service.NewEncryptionKeyring(cfg.Settings.PreviousEncryptionKey, "")
	if err != nil {
		t.Fatal(err)
	}
	repo := repository.NewSMTPRepository(env.DB)
	oldMail := service.NewMailService(repo, oldKey, "http://localhost", logger)
	defer oldMail.Close()
	relay := &repository.SMTPConfig{
		Host: "relay.example.test", Port: 465, Username: "filemonk",
		FromAddress: "sender@example.test", TLSMode: repository.TLSImplicit,
	}
	relay.Password, err = oldMail.Seal(relay, "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := oldMail.SaveRelay(t.Context(), relay, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.Delete(context.Background(), nil); err != nil {
			t.Errorf("remove fixture relay: %v", err)
		}
	})

	db, err := app.OpenDatabase(t.Context(), cfg.Database, logger)
	if err != nil {
		t.Fatal(err)
	}
	rotatingApp, err := app.New(t.Context(), cfg, db, app.Options{Logger: logger, ManualJobs: true})
	if err != nil {
		t.Fatal(err)
	}
	rotatingApp.Close()

	currentKey, err := service.NewEncryptionKeyring(cfg.Settings.EncryptionKey, "")
	if err != nil {
		t.Fatal(err)
	}
	currentMail := service.NewMailService(repo, currentKey, "http://localhost", logger)
	defer currentMail.Close()
	stored, err := currentMail.Relay(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := currentMail.RebindPassword(stored, stored); err != nil {
		t.Fatalf("new key alone cannot decrypt saved password: %v", err)
	}
}
