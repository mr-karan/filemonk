package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestReplicasRefreshRuntimeConfiguration(t *testing.T) {
	env := testutil.NewTestEnv(t)
	admin := env.CreateUser("replica-admin@example.test", "Admin", true)
	token := env.GetToken(admin)
	project := env.CreateProject(admin, "Replica config", "replica-config")
	root := env.GetRootFolder(project)
	link := createFolderLink(t, env, "/api/v1/projects/"+project.Slug+"/share-links", token, root.ID, false)

	// The S3 stand-in stores probe objects and identifies the client's access
	// key when it reads a separate, known object.
	var objects sync.Map
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			objects.Store(r.URL.Path, body)
		case r.Method == http.MethodDelete:
			objects.Delete(r.URL.Path)
		case r.Method == http.MethodGet && r.URL.Path == "/replica-bucket/credential":
			_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
			key, _, _ := strings.Cut(credential, "/")
			_, _ = io.WriteString(w, key)
		case r.Method == http.MethodGet:
			body, ok := objects.Load(r.URL.Path)
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(body.([]byte))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s3.Close)

	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.URL = os.Getenv("TEST_DATABASE_URL")
	if cfg.Database.URL == "" {
		cfg.Database.URL = "postgres://filemonk:devpassword@localhost:5432/filemonk_test?sslmode=disable"
	}
	cfg.Database.MaxConns = 5
	cfg.Server.BaseURL = "http://localhost:8080"
	cfg.Auth.JWTSecret = "test-secret-key-for-testing-only"
	cfg.Storage.Local.RootDir = env.StoragePath
	cfg.Settings.EncryptionKey = newEncryptionKey(t)

	newReplica := func() *app.Application {
		t.Helper()
		logger := slog.New(slog.DiscardHandler)
		db, err := app.OpenDatabase(t.Context(), cfg.Database, logger)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := app.New(t.Context(), cfg, db, app.Options{Logger: logger, ManualJobs: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(instance.Close)
		return instance
	}
	writer := newReplica()
	request := func(instance *app.Application, method, path string, body any, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		var data []byte
		if body != nil {
			data, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res := httptest.NewRecorder()
		instance.Router.ServeHTTP(res, req)
		return res
	}

	const settings = "/api/v1/admin/settings/"
	const locations = settings + "storage/"
	const smtp = settings + "smtp/"
	location := request(writer, http.MethodPost, locations, map[string]any{
		"name": "Replica S3", "type": "s3", "endpoint": s3.URL, "bucket": "replica-bucket",
		"region": "us-east-1", "addressing": "path", "credential_mode": "stored",
		"access_key_id": "old-access", "secret_access_key": "old-secret",
	}, true)
	env.AssertStatus(location, http.StatusCreated)
	locationID := env.ParseResponse(location)["data"].(map[string]any)["id"].(string)
	relay := map[string]any{
		"host": "127.0.0.1", "port": 1, "from_address": "old@example.test", "tls_mode": "none",
	}
	env.AssertStatus(request(writer, http.MethodPut, smtp, relay, true), http.StatusOK)
	reader := newReplica()

	waitFor := func(t *testing.T, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			if condition() {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the second replica still used the old configuration after eight seconds")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	t.Run("public links", func(t *testing.T) {
		path := "/api/v1/s/" + link
		env.AssertStatus(request(reader, http.MethodGet, path, nil, false), http.StatusOK)
		env.AssertStatus(request(writer, http.MethodPut, settings, map[string]bool{"share_links_enabled": false}, true), http.StatusOK)
		waitFor(t, func() bool {
			return request(reader, http.MethodGet, path, nil, false).Code == http.StatusNotFound
		})
	})

	t.Run("storage credentials", func(t *testing.T) {
		accessKey := func() string {
			backend := reader.StorageManager.GetBackend(model.StorageBackendS3)
			if backend == nil {
				return ""
			}
			body, err := backend.Get(t.Context(), "credential")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = body.Close() }()
			data, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		if got := accessKey(); got != "old-access" {
			t.Fatalf("expected the reader to use the initial access key")
		}
		env.AssertStatus(request(writer, http.MethodPut, locations+locationID+"/credentials", map[string]string{
			"credential_mode": repository.CredentialModeStored, "access_key_id": "new-access", "secret_access_key": "new-secret",
		}, true), http.StatusOK)
		waitFor(t, func() bool { return accessKey() == "new-access" })
	})

	t.Run("smtp relay", func(t *testing.T) {
		seen := func(from string) bool {
			res := request(reader, http.MethodGet, smtp, nil, true)
			env.AssertStatus(res, http.StatusOK)
			return strings.Contains(res.Body.String(), from)
		}
		if !seen("old@example.test") {
			t.Fatal("the reader did not use the initial relay")
		}
		addr, received := smtpSink(t)
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatal(err)
		}
		relay["port"] = json.Number(port)
		relay["from_address"] = "new@example.test"
		env.AssertStatus(request(writer, http.MethodPut, smtp, relay, true), http.StatusOK)
		waitFor(t, func() bool { return seen("new@example.test") })
		env.AssertStatus(request(reader, http.MethodPost, smtp+"test", nil, true), http.StatusOK)
		select {
		case message := <-received:
			if !strings.Contains(message, "new@example.test") {
				t.Fatal("the message omitted the new sender")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the new relay did not receive the message")
		}
		env.AssertStatus(request(writer, http.MethodDelete, smtp, nil, true), http.StatusNoContent)
		waitFor(t, func() bool { return seen(`"configured":false`) })
	})
}
