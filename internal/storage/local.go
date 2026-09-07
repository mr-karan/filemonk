package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LocalBackend stores files on the local filesystem.
// It implements Backend but does NOT implement MultipartBackend (multipart
// uploads are not supported for local storage; callers should check this).
type LocalBackend struct {
	rootDir string
	baseURL string // Optional external base URL for presigned links

	// prune serializes directory removal against file creation.
	//
	// Deleting a file removes the directories it leaves empty, and that walk
	// can land between another writer's MkdirAll and its Create: the directory
	// is empty at the moment it is inspected, so it goes, and the writer that
	// just made it fails on a path it had every reason to expect. Retrying the
	// create narrows the window but does not close it — two pruners can take
	// the directory out from under two successive attempts.
	//
	// Writers hold this for reading and the pruner for writing, so the two
	// cannot interleave at all. A read lock per create is nothing next to the
	// file write it guards.
	prune sync.RWMutex
}

// NewLocalBackend creates a new LocalBackend.
// rootDir is the directory under which all files will be stored.
// baseURL, when non-empty, is prepended to keys to generate "presigned" URLs
// (useful in development where files are served statically).
func NewLocalBackend(rootDir, baseURL string) (*LocalBackend, error) {
	if err := os.MkdirAll(rootDir, 0750); err != nil {
		return nil, fmt.Errorf("failed to create local storage root %q: %w", rootDir, err)
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve local storage root: %w", err)
	}
	return &LocalBackend{rootDir: abs, baseURL: baseURL}, nil
}

// Put stores a file at the given key, creating intermediate directories as needed.
// size and contentType are accepted for interface compatibility but not used by
// the local backend.
func (b *LocalBackend) Put(_ context.Context, key string, reader io.Reader, size int64, _ string) error {
	dest, err := b.keyPath(key)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return fmt.Errorf("failed to open local storage root: %w", err)
	}
	defer func() { _ = root.Close() }()

	f, err := b.createUnderDir(root, dest)
	if err != nil {
		return fmt.Errorf("failed to create file %q: %w", key, err)
	}

	// Close is where a buffered write surfaces its ENOSPC or EIO, so it is
	// checked rather than deferred: a silent close failure would record a file
	// whose bytes never landed.
	written, copyErr := io.Copy(f, reader)
	sizeMismatch := size > 0 && written != size
	if copyErr == nil && !sizeMismatch {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if copyErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to write file %q: %w", key, copyErr)
	}
	if closeErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to close file %q after writing: %w", key, closeErr)
	}

	// A declared size that does not match what arrived means the caller and
	// the stream disagree. Keeping the file would record a length the bytes
	// do not support, so the partial write is discarded.
	if sizeMismatch {
		_ = root.Remove(dest)
		return fmt.Errorf("size mismatch writing %q: declared %d, wrote %d", key, size, written)
	}
	// Persist directory entries as well as file contents before acknowledging
	// an upload offset. New ancestor directories must survive a reboot too.
	for dir := filepath.Dir(dest); ; dir = filepath.Dir(dir) {
		directory, err := root.Open(dir)
		if err != nil {
			return fmt.Errorf("opening storage directory for sync: %w", err)
		}
		syncErr := directory.Sync()
		closeErr := directory.Close()
		if err := errors.Join(syncErr, closeErr); err != nil {
			return fmt.Errorf("syncing storage directory: %w", err)
		}
		if dir == "." {
			break
		}
	}

	return nil
}

// Get opens and returns a ReadCloser for the given key.
func (b *LocalBackend) Get(_ context.Context, key string) (io.ReadCloser, error) {
	path, err := b.keyPath(key)
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open local storage root: %w", err)
	}
	f, err := root.Open(path)
	_ = root.Close()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("file %q not found: %w", key, err)
		}
		return nil, fmt.Errorf("failed to open file %q: %w", key, err)
	}
	return f, nil
}

// Delete removes a file. If the file does not exist, no error is returned.
func (b *LocalBackend) Delete(_ context.Context, key string) error {
	path, err := b.keyPath(key)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return fmt.Errorf("failed to open local storage root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to delete file %q: %w", key, err)
	}

	b.pruneEmptyDirs(root, filepath.Dir(path))

	return nil
}

// GetRange returns part of a file without reading what comes before it.
func (b *LocalBackend) GetRange(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	path, err := b.keyPath(key)
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open local storage root: %w", err)
	}
	f, err := root.Open(path)
	_ = root.Close()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("file %q not found: %w", key, err)
		}
		return nil, fmt.Errorf("failed to open file %q: %w", key, err)
	}

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("failed to seek in %q: %w", key, err)
		}
	}

	if length <= 0 {
		return f, nil
	}

	// LimitReader drops the Closer, so the file handle has to be carried
	// alongside it or the descriptor leaks.
	return readCloser{Reader: io.LimitReader(f, length), Closer: f}, nil
}

// readCloser pairs a reader with a closer that owns a different resource.
type readCloser struct {
	io.Reader
	io.Closer
}

// GetPresignedURL returns a URL from which the file can be downloaded.
// If a baseURL was configured the URL is "<baseURL>/<key>", otherwise an error
// is returned (callers should fall back to direct streaming via Get).
// downloadName is ignored: this returns a static path under the configured
// base URL, and whoever serves that path sets the header. When no base URL is
// configured the caller falls back to streaming and sets it there.
func (b *LocalBackend) GetPresignedURL(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	if b.baseURL == "" {
		return "", fmt.Errorf("local backend has no baseURL configured; use Get for direct streaming")
	}
	return b.baseURL + "/" + key, nil
}

// PresignedURLsExpire reports false: the local backend returns a static path
// under the configured base URL and has no way to revoke or time-limit it.
// Deliberately not implemented as `return true` with a TODO — the whole point
// of the capability is that callers can trust the answer.
func (b *LocalBackend) PresignedURLsExpire() bool { return false }

// Exists reports whether a file exists.
func (b *LocalBackend) Exists(_ context.Context, key string) (bool, error) {
	path, err := b.keyPath(key)
	if err != nil {
		return false, err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return false, fmt.Errorf("failed to open local storage root: %w", err)
	}
	defer func() { _ = root.Close() }()

	_, err = root.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("failed to stat file %q: %w", key, err)
}

// Copy duplicates a file from srcKey to dstKey.
func (b *LocalBackend) Copy(_ context.Context, srcKey, dstKey string) error {
	srcPath, err := b.keyPath(srcKey)
	if err != nil {
		return err
	}
	dest, err := b.keyPath(dstKey)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return fmt.Errorf("failed to open local storage root: %w", err)
	}
	defer func() { _ = root.Close() }()

	src, err := root.Open(srcPath)
	if err != nil {
		return fmt.Errorf("failed to open source file %q: %w", srcKey, err)
	}
	defer func() { _ = src.Close() }()

	dst, err := b.createUnderDir(root, dest)
	if err != nil {
		return fmt.Errorf("failed to create destination file %q: %w", dstKey, err)
	}

	// As in Put, the close is where a buffered write can fail, so both errors
	// are gathered before the destination is declared good.
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to copy file from %q to %q: %w", srcKey, dstKey, copyErr)
	}
	if closeErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to close destination file %q: %w", dstKey, closeErr)
	}
	return nil
}

// createUnderDir creates a file, making its parent directories first.
//
// Held against the pruner for the whole MkdirAll-then-Create, which is the only
// way to be sure the directory still exists when the file lands in it. See the
// prune mutex on LocalBackend.
func (b *LocalBackend) createUnderDir(root *os.Root, dest string) (*os.File, error) {
	b.prune.RLock()
	defer b.prune.RUnlock()

	if err := root.MkdirAll(filepath.Dir(dest), 0750); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	return root.OpenFile(dest, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0640)
}

// ErrPathTraversal is returned for a key that tries to escape the storage
// root.
var ErrPathTraversal = errors.New("path traversal in storage key")

// keyPath converts a storage key to a clean path relative to the storage root.
//
// A key containing a ".." element is rejected rather than normalised.
// Cleaning first would be no safer but far less honest: "../../etc/passwd"
// would quietly become "<root>/etc/passwd", turning a caller's bug into a
// write to the wrong file instead of an error. Storage keys are opaque and
// have no legitimate reason to contain "..".
func (b *LocalBackend) keyPath(key string) (string, error) {
	for _, part := range strings.Split(filepath.ToSlash(key), "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: %q", ErrPathTraversal, key)
		}
	}

	rel := filepath.Clean(filepath.FromSlash(strings.TrimLeft(filepath.ToSlash(key), "/")))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrPathTraversal, key)
	}

	return rel, nil
}

// pruneEmptyDirs removes now-empty directories left behind by a delete,
// walking up towards the root. Without this the tree keeps a skeleton of
// every folder that ever held a file.
func (b *LocalBackend) pruneEmptyDirs(root *os.Root, dir string) {
	b.prune.Lock()
	defer b.prune.Unlock()

	for dir != "." && dir != "" {
		f, err := root.Open(dir)
		if err != nil {
			return
		}
		_, readErr := f.Readdirnames(1)
		_ = f.Close()
		if readErr == nil {
			return
		}
		if !errors.Is(readErr, io.EOF) {
			return
		}
		if err := root.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
