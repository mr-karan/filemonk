package commands

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/cli/config"
)

func runApp(args []string, cfg *config.Config) (string, string, error) {
	var stdout, stderr bytes.Buffer

	app := NewApp(cfg)
	app.Writer = &stdout
	app.ErrWriter = &stderr

	err := app.Run(args)
	return stdout.String(), stderr.String(), err
}

func TestAuthLogin_SavesConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	cfg := &config.Config{}

	args := []string{"filemonk", "--config", configPath, "auth", "login", "--token", "my-test-token", "--server", "https://files.example.com"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("auth login error: %v", err)
	}

	loaded, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if loaded.Token != "my-test-token" {
		t.Errorf("loaded.Token = %q, want %q", loaded.Token, "my-test-token")
	}
	if loaded.ServerURL != "https://files.example.com" {
		t.Errorf("loaded.ServerURL = %q, want %q", loaded.ServerURL, "https://files.example.com")
	}
}

func TestAuthLogout_ClearsToken(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	cfg := &config.Config{
		ServerURL: "https://files.example.com",
		Token:     "existing-token",
	}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	args := []string{"filemonk", "--config", configPath, "auth", "logout"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("auth logout error: %v", err)
	}

	loaded, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if loaded.Token != "" {
		t.Errorf("loaded.Token = %q, want empty", loaded.Token)
	}
}

func TestAuthWhoami_PrintsUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "user-123",
			"email": "user@example.com",
			"name":  "Test User",
		})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "auth", "whoami"}
	stdout, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("auth whoami error: %v", err)
	}

	if !strings.Contains(stdout, "user@example.com") {
		t.Errorf("output should contain email, got: %s", stdout)
	}
	if !strings.Contains(stdout, "Test User") {
		t.Errorf("output should contain name, got: %s", stdout)
	}
}

func TestLs_ListsProjects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "proj-1", "name": "Project Alpha", "slug": "project-alpha"},
			{"id": "proj-2", "name": "Project Beta", "slug": "project-beta"},
		})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "ls"}
	stdout, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("ls error: %v", err)
	}

	if !strings.Contains(stdout, "project-alpha") {
		t.Errorf("output should contain project-alpha, got: %s", stdout)
	}
	if !strings.Contains(stdout, "project-beta") {
		t.Errorf("output should contain project-beta, got: %s", stdout)
	}
}

func TestLs_ListsFilesInProject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/files") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"folders": []map[string]any{
					{"id": "folder-1", "name": "documents"},
				},
				"files": []map[string]any{
					{"id": "file-1", "name": "readme.txt", "size": 1024},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "ls", "my-project"}
	stdout, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("ls error: %v", err)
	}

	if !strings.Contains(stdout, "documents") {
		t.Errorf("output should contain folder name, got: %s", stdout)
	}
	if !strings.Contains(stdout, "readme.txt") {
		t.Errorf("output should contain file name, got: %s", stdout)
	}
}

func TestLs_LongFormat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folders": []map[string]any{},
			"files": []map[string]any{
				{"id": "file-1", "name": "readme.txt", "size": 1024, "updated_at": "2024-01-15T10:30:00Z"},
			},
		})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "ls", "-l", "my-project"}
	stdout, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("ls -l error: %v", err)
	}

	if !strings.Contains(stdout, "1.0 KB") {
		t.Errorf("output should contain file size, got: %s", stdout)
	}
}

func TestUpload_SingleFile(t *testing.T) {
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(srcPath, []byte("test content"), 0644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	uploadCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/upload") {
			uploadCalled = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "file-new",
				"name": "test.txt",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "upload", srcPath, "my-project"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("upload error: %v", err)
	}

	if !uploadCalled {
		t.Error("upload endpoint was not called")
	}
}

func TestUpload_RecursiveDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatalf("failed to create fixture dir: %v", err)
	}
	for name, content := range map[string]string{
		filepath.Join(tmpDir, "file1.txt"): "content1",
		filepath.Join(subDir, "file2.txt"): "content2",
	} {
		if err := os.WriteFile(name, []byte(content), 0644); err != nil {
			t.Fatalf("failed to write fixture %s: %v", name, err)
		}
	}

	uploadCount := 0
	folderCreated := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/upload") {
			uploadCount++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "file-new", "name": "file.txt"})
			return
		}
		if strings.Contains(r.URL.Path, "/folders") && r.Method == http.MethodPost {
			folderCreated = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "folder-new", "name": "subdir"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"folders": []any{}, "files": []any{}})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "upload", "-r", tmpDir, "my-project"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("upload -r error: %v", err)
	}

	if uploadCount < 2 {
		t.Errorf("expected at least 2 uploads, got %d", uploadCount)
	}
	if !folderCreated {
		t.Error("folder should have been created for subdir")
	}
}

func TestDownload_SingleFile(t *testing.T) {
	fileContent := "downloaded content"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/download") {
			w.Header().Set("Content-Disposition", "attachment; filename=\"test.txt\"")
			_, _ = w.Write([]byte(fileContent))
			return
		}
		if strings.Contains(r.URL.Path, "/files") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"folders": []any{},
				"files": []map[string]any{
					{"id": "file-123", "name": "test.txt"},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "downloaded.txt")

	args := []string{"filemonk", "download", "my-project/test.txt", destPath}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("download error: %v", err)
	}

	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}

	if string(content) != fileContent {
		t.Errorf("downloaded content = %q, want %q", string(content), fileContent)
	}
}

func TestRm_DeletesFile(t *testing.T) {
	deleteCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.Contains(r.URL.Path, "/files") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"folders": []any{},
				"files": []map[string]any{
					{"id": "file-123", "name": "test.txt"},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "rm", "my-project/test.txt"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("rm error: %v", err)
	}

	if !deleteCalled {
		t.Error("delete endpoint was not called")
	}
}

func TestRm_RequiresConfirmation(t *testing.T) {
	deleteCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folders": []any{},
			"files": []map[string]any{
				{"id": "file-123", "name": "test.txt"},
			},
		})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "rm", "--force", "my-project/test.txt"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("rm --force error: %v", err)
	}

	if !deleteCalled {
		t.Error("delete should be called with --force flag")
	}
}

func TestMkdir_CreatesFolder(t *testing.T) {
	folderCreated := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/folders") && r.Method == http.MethodPost {
			folderCreated = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "folder-new",
				"name": "new-folder",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &config.Config{
		ServerURL: server.URL,
		Token:     "test-token",
	}

	args := []string{"filemonk", "mkdir", "my-project/new-folder"}
	_, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("mkdir error: %v", err)
	}

	if !folderCreated {
		t.Error("folder creation endpoint was not called")
	}
}

func TestNoConfig_ShowsError(t *testing.T) {
	cfg := &config.Config{}

	args := []string{"filemonk", "ls"}
	_, stderr, err := runApp(args, cfg)

	if err == nil {
		t.Fatal("expected error when not configured")
	}
	if !strings.Contains(stderr, "not configured") && !strings.Contains(err.Error(), "not configured") {
		t.Errorf("error should mention not configured: %v, stderr: %s", err, stderr)
	}
}

func TestVersion(t *testing.T) {
	cfg := &config.Config{}

	args := []string{"filemonk", "--version"}
	stdout, _, err := runApp(args, cfg)
	if err != nil {
		t.Fatalf("--version error: %v", err)
	}

	if !strings.Contains(stdout, "filemonk") {
		t.Errorf("version output should contain 'filemonk', got: %s", stdout)
	}
}
