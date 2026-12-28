package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// The credentials these tests store. Distinctive strings, so a leak anywhere —
// an API response, a ciphertext, a rendered page — is found by searching for
// them rather than by inspecting structure.
const (
	probeAccessKey = "AKIAEXAMPLEFINDME0001"
	probeSecretKey = "s3cr3t-find-me-if-this-ever-leaks"
)

// storageFixture supplies a local stand-in for S3 and its own encryption keys.
type storageFixture struct {
	env    *testutil.TestEnv
	svc    *service.StorageConfigService
	repo   *repository.StorageLocationRepository
	router *chi.Mux
	admin  *model.User
	token  string
	// currentKey is kept so a test can rotate: build a second service whose
	// current key is new and whose previous key is this one.
	currentKey string
	logger     *slog.Logger
	open       service.OpenStorageBackend
}

func newStorageFixture(t *testing.T, cfg *config.Config) *storageFixture {
	t.Helper()

	env := testutil.NewTestEnv(t)
	t.Cleanup(env.Close)
	return newStorageFixtureIn(t, env, cfg)
}

func newStorageFixtureIn(t *testing.T, env *testutil.TestEnv, cfg *config.Config) *storageFixture {
	t.Helper()

	repo := repository.NewStorageLocationRepository(env.DB)

	key := newEncryptionKey(t)
	keyring, err := service.NewEncryptionKeyring(key, "")
	if err != nil {
		t.Fatalf("failed to build the keyring: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// There is no external bucket in the fixture. The real probe reads and writes
	// through a new local backend for each open.
	s3Path := t.TempDir()
	open := func(_ context.Context, loc repository.StorageLocation, _ service.StorageCredentials) (storage.Backend, error) {
		if loc.Type == model.StorageBackendS3 {
			return storage.NewLocalBackend(filepath.Join(s3Path, loc.Bucket))
		}
		return storage.NewLocalBackend(loc.Root)
	}
	storageCfg := cfg.Storage
	storageCfg.Local.RootDir = env.StoragePath
	svc, err := service.NewStorageConfigService(t.Context(), repo, keyring, storageCfg, open, logger)
	if err != nil {
		t.Fatalf("failed to initialize storage locations: %v", err)
	}

	admin := env.CreateUser("storage-admin@example.com", "Storage Admin", true)

	authMW := middleware.NewAuthenticator(env.JWTManager, env.UserRepo, env.PATRepo, nil, env.TokenRepo, "http://localhost:8080")
	h := handler.NewSettingsHandler(env.Settings, service.DescribeSystem(cfg), svc, nil, nil, nil)

	r := chi.NewRouter()
	r.Use(middleware.RequestInfo)
	r.Route("/api/v1/admin/settings", func(r chi.Router) {
		r.Use(authMW.Authenticate)
		r.Use(authMW.RequireAdmin)
		h.RegisterRoutes(r)
	})

	return &storageFixture{
		env: env, svc: svc, repo: repo, router: r,
		admin: admin, token: env.GetToken(admin),
		currentKey: key, logger: logger, open: open,
	}
}

func (f *storageFixture) request(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("failed to encode request: %v", err)
		}
		reader = bytes.NewReader(raw)
	}

	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.token)

	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

func (f *storageFixture) actor() model.RequestFacts {
	id := f.admin.ID
	return model.RequestFacts{UserID: &id, ActorLabel: f.admin.Email}
}

func TestStorageChangesPublishActiveBackend(t *testing.T) {
	f := newStorageFixture(t, &config.Config{})
	ctx := t.Context()
	backends := f.svc.Backends()

	view := f.createS3Location(t, "New S3", "new-bucket")
	active := backends.GetBackend(model.StorageBackendS3)
	if active == nil {
		t.Fatal("new storage location could not be used")
	}
	const key = "report.txt"
	if err := active.Put(ctx, key, strings.NewReader("report"), 6, "text/plain"); err != nil {
		t.Fatalf("write object to the new storage location: %v", err)
	}
	creds, err := f.svc.Credentials(ctx, view.StorageLocation)
	if err != nil || creds.AccessKeyID != probeAccessKey || creds.SecretAccessKey != probeSecretKey {
		t.Fatalf("created location could not resolve its stored credentials: %v", err)
	}
	oldBucket, err := f.open(ctx, view.StorageLocation, creds)
	if err != nil {
		t.Fatal(err)
	}

	// An empty location can switch buckets after dropping the credentials
	// bound to its old identity. The test object has no FileMonk file row.
	view, err = f.svc.SetCredentials(ctx, view.ID, service.StorageLocationInput{
		CredentialMode: repository.CredentialModeExternal,
	}, f.actor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Update(ctx, view.ID, inputFrom(view, "other-bucket"), f.actor()); err != nil {
		t.Fatal(err)
	}

	active = backends.GetBackend(model.StorageBackendS3)
	if active == nil {
		t.Fatal("updated storage location could not be used")
	}
	if exists, err := active.Exists(ctx, key); err != nil || exists {
		t.Errorf("updated storage location still sees the old bucket's object: exists=%v err=%v", exists, err)
	}
	if exists, err := oldBucket.Exists(ctx, key); err != nil || !exists {
		t.Errorf("switching buckets lost the old object: exists=%v err=%v", exists, err)
	}
}

// createS3Location makes a location with a stored credential, the way the API
// does.
func (f *storageFixture) createS3Location(t *testing.T, name, bucket string) *service.StorageLocationView {
	t.Helper()

	view, err := f.svc.Create(context.Background(), service.StorageLocationInput{
		Name:            name,
		Type:            model.StorageBackendS3,
		Endpoint:        "https://s3.example.com",
		Bucket:          bucket,
		Region:          "us-east-1",
		Addressing:      repository.AddressingPath,
		CredentialMode:  repository.CredentialModeStored,
		AccessKeyID:     probeAccessKey,
		SecretAccessKey: probeSecretKey,
	}, f.actor())
	if err != nil {
		t.Fatalf("failed to create the storage location: %v", err)
	}
	return view
}

func newEncryptionKey(t *testing.T) string {
	t.Helper()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("failed to generate a key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(key)
}

// testConfig is a bootstrap config with a password in the database URL and a
// JWT secret, so redaction has something to fail at.
func testConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Server.Host = "0.0.0.0"
	cfg.Server.Port = 8080
	cfg.Server.BaseURL = "http://localhost:8080"
	cfg.Database.URL = "postgres://filemonk:" + dbPassword + "@db.internal:5432/filemonk?sslmode=disable"
	cfg.Auth.JWTSecret = jwtSecret
	cfg.Settings.EncryptionKey = "aGVsbG8taGVsbG8taGVsbG8taGVsbG8taGVsbG8taGU="
	cfg.Storage.S3.SecretAccessKey = probeSecretKey
	cfg.Storage.S3.Bucket = "filemonk"
	return cfg
}

const (
	dbPassword = "correct-horse-battery-staple"
	jwtSecret  = "a-jwt-secret-nobody-should-see"
)

// TestStorageCredentials_RoundTripAndNeverReturned is the whole point of
// encrypting them: the service can use the credential, and nothing else can see
// it — not the API, not the row.
func TestStorageCredentials_RoundTripAndNeverReturned(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	ctx := context.Background()

	view := f.createS3Location(t, "Object storage", "filemonk-primary")
	if view.CredentialMode != repository.CredentialModeStored {
		t.Fatalf("expected stored credentials, got %q", view.CredentialMode)
	}

	// The service can still read it back.
	creds, err := f.svc.Credentials(ctx, view.StorageLocation)
	if err != nil {
		t.Fatalf("failed to read the credential back: %v", err)
	}
	if creds.AccessKeyID != probeAccessKey || creds.SecretAccessKey != probeSecretKey {
		t.Fatal("the credential did not survive the round trip")
	}

	// Nothing stored on disk carries the plaintext.
	env, err := f.repo.GetCredential(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to read the envelope: %v", err)
	}
	if bytes.Contains(env.Ciphertext, []byte(probeSecretKey)) || bytes.Contains(env.Ciphertext, []byte(probeAccessKey)) {
		t.Fatal("the stored ciphertext contains the plaintext credential")
	}

	// And no API response carries it either.
	rr := f.request(t, "GET", "/api/v1/admin/settings/storage", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 listing storage, got %d: %s", rr.Code, rr.Body.String())
	}
	assertNoSecrets(t, "the storage section", rr.Body.String())

	// Including the response to the write that supplied it.
	rr = f.request(t, "PUT", "/api/v1/admin/settings/storage/"+view.ID.String()+"/credentials", map[string]string{
		"credential_mode":   repository.CredentialModeStored,
		"access_key_id":     probeAccessKey,
		"secret_access_key": probeSecretKey,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 storing credentials, got %d: %s", rr.Code, rr.Body.String())
	}
	assertNoSecrets(t, "credential update", rr.Body.String())
}

func assertNoSecrets(t *testing.T, where, body string) {
	t.Helper()

	for _, secret := range []string{probeAccessKey, probeSecretKey, dbPassword, jwtSecret} {
		if strings.Contains(body, secret) {
			t.Fatalf("%s leaked a secret in its response", where)
		}
	}
}

// TestStorageCredentials_NonceIsNotReused guards the one mistake that turns
// AES-GCM from sound into broken: the same key and nonce over two messages
// leaks the XOR of the plaintexts and forges the authenticator.
func TestStorageCredentials_NonceIsNotReused(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	ctx := context.Background()

	view := f.createS3Location(t, "Object storage", "filemonk-primary")

	first, err := f.repo.GetCredential(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to read the first envelope: %v", err)
	}

	// The same plaintext again, through the same path.
	if _, err := f.svc.SetCredentials(ctx, view.ID, service.StorageLocationInput{
		CredentialMode:  repository.CredentialModeStored,
		AccessKeyID:     probeAccessKey,
		SecretAccessKey: probeSecretKey,
	}, f.actor()); err != nil {
		t.Fatalf("failed to store the credential a second time: %v", err)
	}

	second, err := f.repo.GetCredential(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to read the second envelope: %v", err)
	}

	if bytes.Equal(first.Nonce, second.Nonce) {
		t.Fatal("the same nonce was used twice")
	}
	if bytes.Equal(first.Ciphertext, second.Ciphertext) {
		t.Fatal("the same plaintext encrypted to the same ciphertext")
	}
}

// TestStorageCredentials_BoundToTheirLocation covers the additional
// authenticated data: a ciphertext lifted onto another location does not
// decrypt into that location's credentials, it does not decrypt at all.
func TestStorageCredentials_BoundToTheirLocation(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	ctx := context.Background()

	source := f.createS3Location(t, "Object storage", "filemonk-primary")

	// A second location, of a type that shares no index with the first.
	other := repository.StorageLocation{
		ID:             uuid.New(),
		Name:           "Elsewhere",
		Type:           model.StorageBackendLocal,
		Root:           t.TempDir(),
		Addressing:     repository.AddressingVirtual,
		CredentialMode: repository.CredentialModeExternal,
		State:          "disabled",
	}
	if err := f.repo.Create(ctx, &other, nil); err != nil {
		t.Fatalf("failed to create the second location: %v", err)
	}

	stolen, err := f.repo.GetCredential(ctx, source.ID)
	if err != nil {
		t.Fatalf("failed to read the envelope: %v", err)
	}

	// Copy it, byte for byte, onto the other location.
	stolen.LocationID = other.ID
	if err := f.repo.SaveCredential(ctx, stolen, repository.CredentialAudit{
		Action: "storage.credential.test", ActorLabel: f.admin.Email,
	}); err != nil {
		t.Fatalf("failed to plant the envelope: %v", err)
	}

	planted, err := f.repo.GetByID(ctx, other.ID)
	if err != nil {
		t.Fatalf("failed to reload the second location: %v", err)
	}
	if _, err := f.svc.Credentials(ctx, *planted); err == nil {
		t.Fatal("a credential sealed for one location decrypted as another")
	}
}

// TestStorageLocation_IdentityFrozenOnceUsed is the rule the design spent the
// most words on: where a location points stops being editable the moment
// something lives there, and it is the service that says so.
func TestStorageLocation_IdentityFrozenOnceUsed(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	ctx := context.Background()

	view := f.createS3Location(t, "Object storage", "filemonk-primary")

	// Nothing stored yet, so the bucket may still change — except that a stored
	// credential is sealed against the identity it was issued for.
	_, err := f.svc.Update(ctx, view.ID, inputFrom(view, "filemonk-secondary"), f.actor())
	if err == nil || !strings.Contains(err.Error(), "external credentials") {
		t.Fatalf("expected a stored credential to block an identity change, got %v", err)
	}

	// Use local disk in place of an S3 backend so the fixture can publish a
	// file for an S3 project without an external bucket.
	f.env.StorageManager.RegisterBackend(model.StorageBackendS3, f.env.StorageManager.GetDefaultBackend())
	user := f.env.CreateUser("owner@example.com", "Owner", false)
	project := f.env.CreateProject(user, "Test Project", "test-project")
	if _, err := f.env.DB.Pool.Exec(ctx,
		`UPDATE projects SET storage_backend = 's3' WHERE id = $1`, project.ID); err != nil {
		t.Fatalf("failed to move the project onto s3: %v", err)
	}
	f.env.CreateFile(f.env.GetRootFolder(project), user, "report.pdf", []byte("content"))

	rr := f.request(t, "PUT", "/api/v1/admin/settings/storage/"+view.ID.String(),
		inputFrom(view, "filemonk-secondary"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 changing the bucket of a used location, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "already holds data") {
		t.Fatalf("expected the refusal to say why, got %s", rr.Body.String())
	}

	// The bucket is unchanged on the record, not merely refused in the reply.
	reloaded, err := f.repo.GetByID(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to reload the location: %v", err)
	}
	if reloaded.Bucket != "filemonk-primary" {
		t.Fatalf("the bucket changed anyway: %q", reloaded.Bucket)
	}

	// A change that leaves identity alone still goes through.
	renamed := inputFrom(view, "filemonk-primary")
	renamed.Name = "Primary object storage"
	rr = f.request(t, "PUT", "/api/v1/admin/settings/storage/"+view.ID.String(), renamed)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected a rename to succeed, got %d: %s", rr.Code, rr.Body.String())
	}

	// And credentials are still rotatable, which is the part operators need.
	rr = f.request(t, "PUT", "/api/v1/admin/settings/storage/"+view.ID.String()+"/credentials", map[string]string{
		"credential_mode":   repository.CredentialModeStored,
		"access_key_id":     "AKIAEXAMPLEROTATED01",
		"secret_access_key": "rotated-secret-value",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("expected credential rotation to succeed, got %d: %s", rr.Code, rr.Body.String())
	}

	rotated, err := f.svc.Credentials(ctx, *reloaded)
	if err != nil {
		t.Fatalf("failed to read the rotated credential: %v", err)
	}
	if rotated.AccessKeyID != "AKIAEXAMPLEROTATED01" {
		t.Fatal("the credential did not rotate")
	}
}

func inputFrom(view *service.StorageLocationView, bucket string) service.StorageLocationInput {
	return service.StorageLocationInput{
		Name:       view.Name,
		Type:       view.Type,
		Endpoint:   view.Endpoint,
		Bucket:     bucket,
		Region:     view.Region,
		Addressing: view.Addressing,
	}
}

// TestSystemSection_RedactsSecrets is the answer to "why can't I see all the
// settings here": everything is shown, and the two values that must never be
// shown are not.
func TestSystemSection_RedactsSecrets(t *testing.T) {
	f := newStorageFixture(t, testConfig())

	rr := f.request(t, "GET", "/api/v1/admin/settings/system", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	body := rr.Body.String()
	assertNoSecrets(t, "the system section", body)

	// It is still useful: the host and database name identify the server.
	if !strings.Contains(body, "db.internal:5432/filemonk") {
		t.Fatalf("expected the database host and name to be shown, got %s", body)
	}
	if !strings.Contains(body, "JWT secret") || !strings.Contains(body, "configured") {
		t.Fatalf("expected the JWT secret to be reported as configured, got %s", body)
	}

	// A non-administrator sees none of it.
	user := f.env.CreateUser("regular@example.com", "Regular", false)
	req := httptest.NewRequest("GET", "/api/v1/admin/settings/system", nil)
	req.Header.Set("Authorization", "Bearer "+f.env.GetToken(user))
	forbidden := httptest.NewRecorder()
	f.router.ServeHTTP(forbidden, req)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a non-administrator, got %d", forbidden.Code)
	}
}

// TestCredentialRotationCompletesItself covers a rotation that was documented
// and never happened.
//
// config.sample.huml tells an operator to rotate by moving the old key to
// settings.previous_encryption_key so existing credentials still open while
// they are re-sealed. Nothing re-sealed them. An operator who followed the
// instructions and later dropped the previous key found those locations
// permanently unopenable — the rotation looked like it worked, right up to the
// point of no return.
func TestCredentialRotationCompletesItself(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	ctx := context.Background()

	view := f.createS3Location(t, "Rotate Me", "rotate-me")

	sealed, err := f.repo.GetCredential(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to read the envelope: %v", err)
	}
	oldKeyID := sealed.KeyID

	loc, err := f.repo.GetByID(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to read the location: %v", err)
	}

	// Rotate: a new key becomes current, the original stays accepted. This is
	// exactly what the documented procedure produces.
	rotated := f.withKeyring(t, newEncryptionKey(t), f.currentKey)

	creds, err := rotated.Credentials(ctx, *loc)
	if err != nil {
		t.Fatalf("the credential did not open during rotation: %v", err)
	}
	if creds.AccessKeyID != probeAccessKey {
		t.Fatalf("credential opened but came back wrong: %q", creds.AccessKeyID)
	}

	// Starting with the rotated keyring should have re-sealed it under the new key.
	sealed, err = f.repo.GetCredential(ctx, view.ID)
	if err != nil {
		t.Fatalf("failed to re-read the envelope: %v", err)
	}
	if sealed.KeyID == oldKeyID {
		t.Fatal("still sealed under the old key — dropping previous_encryption_key " +
			"would leave this credential permanently unopenable, which is what " +
			"the documented rotation tells an operator to do next")
	}
}

// withKeyring returns a second service over the same repository with a
// different keyring, which is how a rotation is expressed: new key current,
// old key still accepted.
func (f *storageFixture) withKeyring(t *testing.T, current, previous string) *service.StorageConfigService {
	t.Helper()

	keyring, err := service.NewEncryptionKeyring(current, previous)
	if err != nil {
		t.Fatalf("failed to build the rotated keyring: %v", err)
	}

	svc, err := service.NewStorageConfigService(t.Context(), f.repo, keyring, config.StorageConfig{
		Local: config.LocalStorageConfig{RootDir: f.env.StoragePath},
	}, f.open, f.logger)
	if err != nil {
		t.Fatalf("failed to initialize storage locations with rotated key: %v", err)
	}
	return svc
}

func TestFailedCredentialCreationLeavesNoStorageLocation(t *testing.T) {
	f := newStorageFixture(t, testConfig())
	withoutKey := f.withKeyring(t, "", "")
	_, err := withoutKey.Create(t.Context(), service.StorageLocationInput{
		Name: "S3 with missing encryption key", Type: model.StorageBackendS3, Bucket: "storage",
		CredentialMode: repository.CredentialModeStored, AccessKeyID: probeAccessKey,
		SecretAccessKey: probeSecretKey,
	}, f.actor())
	if err == nil {
		t.Fatal("expected creating a stored credential without an encryption key to fail")
	}
	if _, err := f.repo.GetActiveByType(t.Context(), model.StorageBackendS3); !errors.Is(err, repository.ErrStorageLocationNotFound) {
		t.Fatalf("failed create occupied the active backend slot: %v", err)
	}
}

func TestStorageLocationCannotRetypeABackendUsedByAnEmptyProject(t *testing.T) {
	f := newStorageFixture(t, &config.Config{})
	loc, err := f.repo.GetActiveByType(t.Context(), model.StorageBackendLocal)
	if err != nil {
		t.Fatal(err)
	}
	f.env.CreateProject(f.admin, "Empty local project", "empty-local")
	if _, err := f.svc.Update(t.Context(), loc.ID, service.StorageLocationInput{
		Name: loc.Name, Type: model.StorageBackendS3, Bucket: "storage",
	}, f.actor()); err == nil {
		t.Fatal("a project lost the active backend it references")
	}
	if !f.svc.Backends().IsConfigured(model.StorageBackendLocal) {
		t.Fatal("the local backend was removed")
	}
}
