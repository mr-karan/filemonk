package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
)

const localBackendLabel = "local"

type LocalBackend struct {
	rootDir         string
	downloadedBytes *metrics.Counter
	uploadedBytes   *metrics.Counter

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

func NewLocalBackend(rootDir string) (*LocalBackend, error) {
	if err := os.MkdirAll(rootDir, 0750); err != nil {
		return nil, fmt.Errorf("failed to create local storage root %q: %w", rootDir, err)
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve local storage root: %w", err)
	}
	return &LocalBackend{
		rootDir:         abs,
		downloadedBytes: metrics.StorageBytesTransferred.WithLabelValues(localBackendLabel, "download"),
		uploadedBytes:   metrics.StorageBytesTransferred.WithLabelValues(localBackendLabel, "upload"),
	}, nil
}

// Put stores a file at the given key, creating intermediate directories as needed.
// A negative size means the length is unknown.
func (b *LocalBackend) Put(_ context.Context, key string, reader io.Reader, size int64, _ string) (err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "put", started, err) }()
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
	sizeMismatch := size >= 0 && written != size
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

	if sizeMismatch {
		_ = root.Remove(dest)
		return fmt.Errorf("size mismatch writing %q: declared %d, wrote %d", key, size, written)
	}
	if err := syncParents(root, dest); err != nil {
		return err
	}

	b.uploadedBytes.AddInt64(written)
	return nil
}

// syncParents persists directory entries as well as file contents before a
// write is acknowledged. New ancestor directories must survive a reboot too.
func syncParents(root *os.Root, dest string) error {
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
			return nil
		}
	}
}

func (b *LocalBackend) Get(_ context.Context, key string) (_ io.ReadCloser, err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "get", started, err) }()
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
	return &countingLocalFile{File: f, counter: b.downloadedBytes}, nil
}

// Delete removes a file. If the file does not exist, no error is returned.
func (b *LocalBackend) Delete(_ context.Context, key string) (err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "delete", started, err) }()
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

func (b *LocalBackend) GetRange(_ context.Context, key string, offset, length int64) (_ io.ReadCloser, err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "get_range", started, err) }()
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
		return &countingLocalFile{File: f, counter: b.downloadedBytes}, nil
	}

	// LimitReader drops the Closer, so the file handle has to be carried
	// alongside it or the descriptor leaks.
	return &countingReadCloser{
		ReadCloser: readCloser{Reader: io.LimitReader(f, length), Closer: f},
		counter:    b.downloadedBytes,
	}, nil
}

// Keep the file's seek and random access paths for HTTP ranges and S3 copies.
type countingLocalFile struct {
	*os.File
	counter *metrics.Counter
}

func (f *countingLocalFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.counter.Add(n)
	return n, err
}

func (f *countingLocalFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	f.counter.Add(n)
	return n, err
}

func (f *countingLocalFile) WriteTo(w io.Writer) (int64, error) {
	n, err := f.File.WriteTo(w)
	f.counter.AddInt64(n)
	return n, err
}

type readCloser struct {
	io.Reader
	io.Closer
}

// GetPresignedURL returns an error because local files are streamed by the server.
func (b *LocalBackend) PresignedURLsExpire() bool { return false }

func (b *LocalBackend) GetPresignedURL(context.Context, string, string, time.Duration) (string, error) {
	return "", fmt.Errorf("local storage does not support presigned URLs")
}

func (b *LocalBackend) Exists(_ context.Context, key string) (_ bool, err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "exists", started, err) }()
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

func (b *LocalBackend) Copy(_ context.Context, srcKey, dstKey string) (err error) {
	started := time.Now()
	defer func() { observeOperation(localBackendLabel, "copy", started, err) }()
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

	_, copyErr := io.Copy(dst, src)
	if copyErr == nil {
		copyErr = dst.Sync()
	}
	closeErr := dst.Close()
	if copyErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to copy file from %q to %q: %w", srcKey, dstKey, copyErr)
	}
	if closeErr != nil {
		_ = root.Remove(dest)
		return fmt.Errorf("failed to close destination file %q: %w", dstKey, closeErr)
	}
	return syncParents(root, dest)
}

func (b *LocalBackend) List(ctx context.Context, fn func([]Object) error) error {
	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return fmt.Errorf("failed to open local storage root: %w", err)
	}
	defer func() { _ = root.Close() }()

	batch := make([]Object, 0, listBatchSize)
	started := time.Now()
	flush := func() error {
		observeOperation(localBackendLabel, "list", started, nil)
		err := fn(batch)
		batch, started = batch[:0], time.Now()
		return err
	}
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// Uploads and deletions go on during the walk.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			observeOperation(localBackendLabel, "list", started, err)
			return fmt.Errorf("failed to list local storage: %w", err)
		}
		if entry.IsDir() {
			// The root can be a mount point with directories the server may not read.
			if path != "." && !strings.Contains(path, "/") && path != "uploads" && !isUUID(path) {
				return fs.SkipDir
			}
			return nil
		}
		if !isObjectKey(path) {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			observeOperation(localBackendLabel, "list", started, err)
			return fmt.Errorf("failed to list local storage: %w", err)
		}
		batch = append(batch, Object{Key: path, SizeBytes: info.Size(), ModifiedAt: info.ModTime()})
		if len(batch) == listBatchSize {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

func (b *LocalBackend) createUnderDir(root *os.Root, dest string) (*os.File, error) {
	b.prune.RLock()
	defer b.prune.RUnlock()

	if err := root.MkdirAll(filepath.Dir(dest), 0750); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	return root.OpenFile(dest, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0640)
}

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
