package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestNewLocalBackend(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name    string
		root    string
		wantErr bool
	}{
		{
			name:    "valid config",
			root:    tmpDir,
			wantErr: false,
		},
		{
			name:    "creates nested directory",
			root:    filepath.Join(tmpDir, "nested", "path"),
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend, err := NewLocalBackend(tt.root, "")
			if (err != nil) != tt.wantErr {
				t.Errorf("NewLocalBackend() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && backend == nil {
				t.Error("NewLocalBackend() returned nil backend")
			}
		})
	}
}

func TestLocalBackend_PutAndGet(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	content := []byte("hello world")
	key := "test/file.txt"

	err := backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain")
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	reader, err := backend.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	defer func() { _ = reader.Close() }()

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}

	if !bytes.Equal(got, content) {
		t.Errorf("Get() content = %q, want %q", got, content)
	}
}

func TestLocalBackend_Put_SizeMismatch(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	content := []byte("hello")
	key := "test/file.txt"

	err := backend.Put(ctx, key, bytes.NewReader(content), 100, "text/plain")
	if err == nil {
		t.Error("Put() should fail with size mismatch")
	}

	exists, _ := backend.Exists(ctx, key)
	if exists {
		t.Error("File should not exist after failed Put")
	}
}

func TestLocalBackend_Put_ZeroSizeMismatch(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	const key = "test/file.txt"
	if err := backend.Put(t.Context(), key, bytes.NewBufferString("hello"), 0, "text/plain"); err == nil {
		t.Error("Put accepted a nonempty stream with declared size zero")
	}
	exists, err := backend.Exists(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("file exists after size mismatch")
	}
}

func TestLocalBackend_Get_NotFound(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	_, err := backend.Get(ctx, "nonexistent.txt")
	if err == nil {
		t.Error("Get() should fail for nonexistent file")
	}
}

func TestLocalBackend_Delete(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	content := []byte("test")
	key := "delete/me.txt"

	_ = backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain")

	err := backend.Delete(ctx, key)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	exists, _ := backend.Exists(ctx, key)
	if exists {
		t.Error("File should not exist after Delete")
	}
}

func TestLocalBackend_Delete_NotFound(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	err := backend.Delete(ctx, "nonexistent.txt")
	if err != nil {
		t.Errorf("Delete() should return nil for nonexistent file, got %v", err)
	}
}

func TestLocalBackend_Exists(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	key := "exists/test.txt"

	exists, err := backend.Exists(ctx, key)
	if err != nil {
		t.Fatalf("Exists() error = %v", err)
	}
	if exists {
		t.Error("Exists() = true, want false for new key")
	}

	content := []byte("test")
	_ = backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain")

	exists, err = backend.Exists(ctx, key)
	if err != nil {
		t.Fatalf("Exists() error = %v", err)
	}
	if !exists {
		t.Error("Exists() = false, want true after Put")
	}
}

func TestLocalBackend_Copy(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	content := []byte("copy me")
	srcKey := "src/file.txt"
	dstKey := "dst/file.txt"

	_ = backend.Put(ctx, srcKey, bytes.NewReader(content), int64(len(content)), "text/plain")

	err := backend.Copy(ctx, srcKey, dstKey)
	if err != nil {
		t.Fatalf("Copy() error = %v", err)
	}

	reader, err := backend.Get(ctx, dstKey)
	if err != nil {
		t.Fatalf("Get() error after Copy = %v", err)
	}
	defer func() { _ = reader.Close() }()

	got, _ := io.ReadAll(reader)
	if !bytes.Equal(got, content) {
		t.Errorf("Copy() content = %q, want %q", got, content)
	}

	exists, _ := backend.Exists(ctx, srcKey)
	if !exists {
		t.Error("Source file should still exist after Copy")
	}
}

func TestLocalBackend_GetPresignedURL(t *testing.T) {
	backend, _ := NewLocalBackend(t.TempDir(), "")
	ctx := context.Background()

	_, err := backend.GetPresignedURL(ctx, "any-key", "any-name.txt", 0)
	if err == nil {
		t.Error("GetPresignedURL() should return error for local storage")
	}
}

func TestLocalBackend_DeleteCleansEmptyDirs(t *testing.T) {
	tmpDir := t.TempDir()
	backend, _ := NewLocalBackend(tmpDir, "")
	ctx := context.Background()

	content := []byte("test")
	key := "deep/nested/path/file.txt"

	_ = backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain")

	nestedPath := filepath.Join(tmpDir, "deep", "nested", "path")
	if _, err := os.Stat(nestedPath); os.IsNotExist(err) {
		t.Fatal("Nested path should exist after Put")
	}

	_ = backend.Delete(ctx, key)

	deepPath := filepath.Join(tmpDir, "deep")
	if _, err := os.Stat(deepPath); !os.IsNotExist(err) {
		t.Error("Empty parent directories should be cleaned up after Delete")
	}
}
