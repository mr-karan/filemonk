package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestNewLocalBackendCreatesStorageRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "nested", "storage")
	backend, err := NewLocalBackend(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Put(t.Context(), "file.txt", bytes.NewBufferString("abc"), 3, "text/plain"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "file.txt"))
	if err != nil || string(got) != "abc" {
		t.Errorf("file at configured storage root = %q, %v, want abc", got, err)
	}
}

func TestLocalBackend_PutAndGet(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	content := []byte("hello world")
	key := "test/file.txt"

	err = backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain")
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
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	content := []byte("hello")
	key := "test/file.txt"

	err = backend.Put(ctx, key, bytes.NewReader(content), 100, "text/plain")
	if err == nil {
		t.Error("Put() should fail with size mismatch")
	}

	exists, err := backend.Exists(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("File should not exist after failed Put")
	}
}

func TestLocalBackend_Put_ZeroSizeMismatch(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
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
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, err = backend.Get(ctx, "nonexistent.txt")
	if err == nil {
		t.Error("Get() should fail for nonexistent file")
	}
}

func TestLocalBackend_Delete(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	content := []byte("test")
	key := "delete/me.txt"

	if err := backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	err = backend.Delete(ctx, key)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	exists, err := backend.Exists(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("File should not exist after Delete")
	}
}

func TestLocalBackend_Delete_NotFound(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	err = backend.Delete(ctx, "nonexistent.txt")
	if err != nil {
		t.Errorf("Delete() should return nil for nonexistent file, got %v", err)
	}
}

func TestLocalBackend_Exists(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	if err := backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	exists, err = backend.Exists(ctx, key)
	if err != nil {
		t.Fatalf("Exists() error = %v", err)
	}
	if !exists {
		t.Error("Exists() = false, want true after Put")
	}
}

func TestLocalBackend_Copy(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	content := []byte("copy me")
	srcKey := "src/file.txt"
	dstKey := "dst/file.txt"

	if err := backend.Put(ctx, srcKey, bytes.NewReader(content), int64(len(content)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	err = backend.Copy(ctx, srcKey, dstKey)
	if err != nil {
		t.Fatalf("Copy() error = %v", err)
	}

	reader, err := backend.Get(ctx, dstKey)
	if err != nil {
		t.Fatalf("Get() error after Copy = %v", err)
	}
	defer func() { _ = reader.Close() }()

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Copy() content = %q, want %q", got, content)
	}

	exists, err := backend.Exists(ctx, srcKey)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Error("Source file should still exist after Copy")
	}
}

func TestLocalBackend_GetPresignedURL(t *testing.T) {
	backend, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, err = backend.GetPresignedURL(ctx, "any-key", "any-name.txt", 0)
	if err == nil {
		t.Error("GetPresignedURL() should return error for local storage")
	}
}

func TestLocalBackend_DeleteCleansEmptyDirs(t *testing.T) {
	tmpDir := t.TempDir()
	backend, err := NewLocalBackend(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	content := []byte("test")
	key := "deep/nested/path/file.txt"

	if err := backend.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	nestedPath := filepath.Join(tmpDir, "deep", "nested", "path")
	if _, err := os.Stat(nestedPath); err != nil {
		t.Fatalf("stat nested path after Put: %v", err)
	}

	if err := backend.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}

	deepPath := filepath.Join(tmpDir, "deep")
	if _, err := os.Stat(deepPath); !os.IsNotExist(err) {
		t.Error("Empty parent directories should be cleaned up after Delete")
	}
}
