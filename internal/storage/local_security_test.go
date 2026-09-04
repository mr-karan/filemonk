package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalBackend_PathTraversal(t *testing.T) {
	tmpDir := t.TempDir()

	backend, err := NewLocalBackend(tmpDir, "")
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	tests := []struct {
		name      string
		key       string
		wantErr   bool
		errString string
	}{
		{
			name:    "valid simple key",
			key:     "file.txt",
			wantErr: false,
		},
		{
			name:    "valid nested key",
			key:     "project/folder/file.txt",
			wantErr: false,
		},
		{
			name:      "path traversal with ../",
			key:       "../outside.txt",
			wantErr:   true,
			errString: "path traversal",
		},
		{
			name:      "path traversal with nested ../",
			key:       "foo/../../../etc/passwd",
			wantErr:   true,
			errString: "path traversal",
		},
		{
			name:    "key with leading slash is valid (folder paths)",
			key:     "/project/folder/file.txt",
			wantErr: false,
		},
		{
			name:    "key with dots in name is valid",
			key:     "file.backup.tar.gz",
			wantErr: false,
		},
		{
			name:    "deeply nested valid path",
			key:     "a/b/c/d/e/f.txt",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+"_Put", func(t *testing.T) {
			content := strings.NewReader("test content")
			err := backend.Put(context.Background(), tt.key, content, 12, "text/plain")

			if tt.wantErr {
				if err == nil {
					t.Errorf("Put() expected error containing %q, got nil", tt.errString)
					return
				}
				if !strings.Contains(err.Error(), tt.errString) {
					t.Errorf("Put() error = %v, want error containing %q", err, tt.errString)
				}
			} else {
				if err != nil {
					t.Errorf("Put() unexpected error: %v", err)
				}
			}
		})

		t.Run(tt.name+"_Get", func(t *testing.T) {
			_, err := backend.Get(context.Background(), tt.key)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Get() expected error containing %q, got nil", tt.errString)
					return
				}
				if !strings.Contains(err.Error(), tt.errString) {
					t.Errorf("Get() error = %v, want error containing %q", err, tt.errString)
				}
			}
		})

		t.Run(tt.name+"_Delete", func(t *testing.T) {
			err := backend.Delete(context.Background(), tt.key)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Delete() expected error containing %q, got nil", tt.errString)
					return
				}
				if !strings.Contains(err.Error(), tt.errString) {
					t.Errorf("Delete() error = %v, want error containing %q", err, tt.errString)
				}
			}
		})

		t.Run(tt.name+"_Exists", func(t *testing.T) {
			_, err := backend.Exists(context.Background(), tt.key)

			if tt.wantErr {
				if err == nil {
					t.Errorf("Exists() expected error containing %q, got nil", tt.errString)
					return
				}
				if !strings.Contains(err.Error(), tt.errString) {
					t.Errorf("Exists() error = %v, want error containing %q", err, tt.errString)
				}
			}
		})
	}
}

func TestLocalBackend_CopyPathTraversal(t *testing.T) {
	tmpDir := t.TempDir()

	backend, err := NewLocalBackend(tmpDir, "")
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	ctx := context.Background()
	validKey := "source.txt"
	err = backend.Put(ctx, validKey, strings.NewReader("content"), 7, "text/plain")
	if err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	tests := []struct {
		name    string
		srcKey  string
		dstKey  string
		wantErr bool
	}{
		{
			name:    "valid copy",
			srcKey:  validKey,
			dstKey:  "dest.txt",
			wantErr: false,
		},
		{
			name:    "traversal in source",
			srcKey:  "../etc/passwd",
			dstKey:  "dest.txt",
			wantErr: true,
		},
		{
			name:    "traversal in destination",
			srcKey:  validKey,
			dstKey:  "../outside.txt",
			wantErr: true,
		},
		{
			name:    "traversal in both",
			srcKey:  "../etc/passwd",
			dstKey:  "../etc/shadow",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := backend.Copy(ctx, tt.srcKey, tt.dstKey)
			if (err != nil) != tt.wantErr {
				t.Errorf("Copy() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestLocalBackend_PathValidation(t *testing.T) {
	tmpDir := t.TempDir()

	backend, err := NewLocalBackend(tmpDir, "")
	if err != nil {
		t.Fatalf("failed to create backend: %v", err)
	}

	testContent := "secure content"
	ctx := context.Background()

	err = backend.Put(ctx, "test.txt", strings.NewReader(testContent), int64(len(testContent)), "text/plain")
	if err != nil {
		t.Fatalf("failed to put file: %v", err)
	}

	expectedPath := filepath.Join(tmpDir, "test.txt")
	if _, err := os.Stat(expectedPath); os.IsNotExist(err) {
		t.Errorf("file should exist at %s", expectedPath)
	}

	outsidePath := filepath.Join(filepath.Dir(tmpDir), "escaped.txt")
	if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
		t.Errorf("no file should exist outside root at %s", outsidePath)
	}
}

func TestLocalBackend_RejectsSymlinkEscape(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0600); err != nil {
		t.Fatalf("write outside fixture: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape")); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}

	backend, err := NewLocalBackend(rootDir, "")
	if err != nil {
		t.Fatalf("create backend: %v", err)
	}

	ctx := context.Background()
	if _, err := backend.Get(ctx, "escape/secret.txt"); err == nil {
		t.Fatal("Get followed a symlink outside the storage root")
	}
	if err := backend.Put(ctx, "escape/written.txt", strings.NewReader("bad"), 3, "text/plain"); err == nil {
		t.Fatal("Put followed a symlink outside the storage root")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "written.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside file exists after rejected Put: %v", err)
	}
	if err := backend.Delete(ctx, "escape/secret.txt"); err == nil {
		t.Fatal("Delete followed a symlink outside the storage root")
	}
}
