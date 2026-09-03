package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	c := New("https://example.com", "test-token")

	if c.baseURL != "https://example.com" {
		t.Errorf("baseURL = %q, want %q", c.baseURL, "https://example.com")
	}
	if c.token != "test-token" {
		t.Errorf("token = %q, want %q", c.token, "test-token")
	}
}

func TestClient_WhoAmI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/me" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected auth header: %s", r.Header.Get("Authorization"))
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "user-123",
			"email": "user@example.com",
			"name":  "Test User",
		})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	user, err := c.WhoAmI(context.Background())
	if err != nil {
		t.Fatalf("WhoAmI() error = %v", err)
	}

	if user.ID != "user-123" {
		t.Errorf("user.ID = %q, want %q", user.ID, "user-123")
	}
	if user.Email != "user@example.com" {
		t.Errorf("user.Email = %q, want %q", user.Email, "user@example.com")
	}
}

func TestClient_ListProjects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "proj-1", "name": "Project 1", "slug": "project-1"},
			{"id": "proj-2", "name": "Project 2", "slug": "project-2"},
		})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	projects, err := c.ListProjects(context.Background())
	if err != nil {
		t.Fatalf("ListProjects() error = %v", err)
	}

	if len(projects) != 2 {
		t.Errorf("len(projects) = %d, want 2", len(projects))
	}
	if projects[0].Slug != "project-1" {
		t.Errorf("projects[0].Slug = %q, want %q", projects[0].Slug, "project-1")
	}
}

func TestClient_ListFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/projects/my-project/files") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"folders": []map[string]any{
				{"id": "folder-1", "name": "Documents"},
			},
			"files": []map[string]any{
				{"id": "file-1", "name": "readme.txt", "size": 1024},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	result, err := c.ListFiles(context.Background(), "my-project", "")
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}

	if len(result.Folders) != 1 {
		t.Errorf("len(result.Folders) = %d, want 1", len(result.Folders))
	}
	if len(result.Files) != 1 {
		t.Errorf("len(result.Files) = %d, want 1", len(result.Files))
	}
	if result.Files[0].Name != "readme.txt" {
		t.Errorf("result.Files[0].Name = %q, want %q", result.Files[0].Name, "readme.txt")
	}
}

func TestClient_Download(t *testing.T) {
	fileContent := "Hello, FileMonk!"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/projects/my-project/files/") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if !strings.HasSuffix(r.URL.Path, "/download") {
			t.Errorf("path should end with /download: %s", r.URL.Path)
		}

		w.Header().Set("Content-Disposition", "attachment; filename=\"test.txt\"")
		_, _ = w.Write([]byte(fileContent))
	}))
	defer server.Close()

	c := New(server.URL, "test-token")

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "downloaded.txt")

	err := c.Download(context.Background(), "my-project", "file-123", destPath)
	if err != nil {
		t.Fatalf("Download() error = %v", err)
	}

	content, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}

	if string(content) != fileContent {
		t.Errorf("downloaded content = %q, want %q", string(content), fileContent)
	}
}

func TestClient_Delete(t *testing.T) {
	deleteCalled := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if !strings.HasPrefix(r.URL.Path, "/api/v1/projects/my-project/files/") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		deleteCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	err := c.Delete(context.Background(), "my-project", "file-123")
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	if !deleteCalled {
		t.Error("delete endpoint was not called")
	}
}

func TestClient_CreateFolder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != "/api/v1/projects/my-project/folders" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unparseable folder-create body: %v", err)
		}

		if req["name"] != "new-folder" {
			t.Errorf("folder name = %q, want %q", req["name"], "new-folder")
		}

		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   "folder-new",
			"name": "new-folder",
		})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	folder, err := c.CreateFolder(context.Background(), "my-project", "", "new-folder")
	if err != nil {
		t.Fatalf("CreateFolder() error = %v", err)
	}

	if folder.Name != "new-folder" {
		t.Errorf("folder.Name = %q, want %q", folder.Name, "new-folder")
	}
}

func TestClient_Upload(t *testing.T) {
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "upload.txt")
	if err := os.WriteFile(srcPath, []byte("upload content"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	uploadCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/upload") {
			uploadCalled = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "file-new",
				"name": "upload.txt",
			})
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	file, err := c.Upload(context.Background(), "my-project", "", srcPath)
	if err != nil {
		t.Fatalf("Upload() error = %v", err)
	}

	if !uploadCalled {
		t.Error("upload endpoint was not called")
	}
	if file.Name != "upload.txt" {
		t.Errorf("file.Name = %q, want %q", file.Name, "upload.txt")
	}
}

func TestClient_ErrorHandling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "invalid token",
		})
	}))
	defer server.Close()

	c := New(server.URL, "bad-token")
	_, err := c.WhoAmI(context.Background())

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "401") && !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("error should indicate unauthorized: %v", err)
	}
}

func TestClient_ResolveFilePath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		folderID := r.URL.Query().Get("folder_id")

		if r.URL.Path == "/api/v1/projects/my-project/files" && folderID == "folder-docs" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"folders": []map[string]any{},
				"files": []map[string]any{
					{"id": "file-guide", "name": "guide.md"},
				},
			})
			return
		}
		if r.URL.Path == "/api/v1/projects/my-project/files" && folderID == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"folders": []map[string]any{
					{"id": "folder-docs", "name": "docs"},
				},
				"files": []map[string]any{
					{"id": "file-readme", "name": "readme.txt"},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"folders": []map[string]any{}, "files": []map[string]any{}})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")

	tests := []struct {
		path     string
		wantID   string
		wantType string
		wantErr  bool
	}{
		{"readme.txt", "file-readme", "file", false},
		{"docs", "folder-docs", "folder", false},
		{"docs/guide.md", "file-guide", "file", false},
		{"nonexistent.txt", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			id, itemType, err := c.ResolveFilePath(context.Background(), "my-project", tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ResolveFilePath(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
				return
			}
			if id != tt.wantID {
				t.Errorf("ResolveFilePath(%q) id = %q, want %q", tt.path, id, tt.wantID)
			}
			if itemType != tt.wantType {
				t.Errorf("ResolveFilePath(%q) type = %q, want %q", tt.path, itemType, tt.wantType)
			}
		})
	}
}
