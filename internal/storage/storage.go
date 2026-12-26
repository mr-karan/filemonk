package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"sort"
	"sync"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
)

type Backend interface {
	RangeReader

	PresignedURLsExpire() bool

	Put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error

	Get(ctx context.Context, key string) (io.ReadCloser, error)

	Delete(ctx context.Context, key string) error

	// GetPresignedURL returns a presigned URL for downloading.
	//
	// downloadName is the filename the browser should save as. It is a
	// parameter rather than something the caller bolts on afterwards because
	// with an object store it cannot be bolted on afterwards: the browser is
	// redirected straight to the store, so the only chance to say "this is an
	// attachment called report.pdf" is inside the signature. Without it the
	// store answers with no Content-Disposition, and the browser either
	// displays the file or saves it under the opaque storage key.
	GetPresignedURL(ctx context.Context, key, downloadName string, expiry time.Duration) (string, error)

	Exists(ctx context.Context, key string) (bool, error)

	Copy(ctx context.Context, srcKey, dstKey string) error

	// List passes every object that FileMonk stored to fn, in batches. It
	// leaves out anything whose key FileMonk could not have made.
	List(ctx context.Context, fn func([]Object) error) error
}

type Object struct {
	Key        string
	SizeBytes  int64
	ModifiedAt time.Time
}

// listBatchSize is the most objects S3 returns for one request.
const listBatchSize = 1000

// RangeReader is implemented by backends that can serve part of an object
// without transferring the rest.
//
// Without it a Range request costs a full object read: a client seeking to the
// middle of a video, or macOS Finder reading a file's header to decide what it
// is, pulls every byte from the start each time. Over WebDAV that is the
// difference between a mount that feels like a disk and one that does not.
type RangeReader interface {
	// GetRange returns length bytes starting at offset. A length of zero or
	// less means "to the end of the object".
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
}

// NewRangeSeeker adapts a RangeReader into a ReadSeeker over one object, so a
// caller can hand it to http.ServeContent and get correct Range, If-Range and
// 206 handling rather than reimplementing the protocol.
//
// Reads are lazy: no request is made until the first Read, and a Read after a
// Seek to a new position starts a new ranged request. That suits how clients
// actually behave — seek, read a little, seek again — and costs one request per
// seek rather than one per byte.
func NewRangeSeeker(ctx context.Context, b RangeReader, key string, size int64) *RangeSeeker {
	return &RangeSeeker{ctx: ctx, backend: b, key: key, size: size}
}

// OpenSeekable opens the object before the response starts so a storage error
// can be reported. Keep that body for sequential reads and use ranges after a seek.
func OpenSeekable(ctx context.Context, b Backend, key string, size int64) (io.ReadSeekCloser, error) {
	body, err := b.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if reader, ok := body.(io.ReadSeekCloser); ok {
		return reader, nil
	}
	reader := NewRangeSeeker(ctx, b, key, size)
	reader.body, reader.remaining = body, size
	return reader, nil
}

type RangeSeeker struct {
	ctx     context.Context
	backend RangeReader
	key     string
	size    int64

	offset     int64
	body       io.ReadCloser
	bodyOffset int64
	remaining  int64
}

func (s *RangeSeeker) Read(p []byte) (int, error) {
	if s.offset >= s.size {
		return 0, io.EOF
	}

	if s.bodyOffset != s.offset {
		s.closeBody()
	}
	if s.body == nil {
		if err := s.openWindow(); err != nil {
			return 0, err
		}
	}

	n, err := s.body.Read(p)
	s.offset += int64(n)
	s.bodyOffset = s.offset
	s.remaining -= int64(n)

	if errors.Is(err, io.EOF) && s.remaining <= 0 && s.offset < s.size {
		s.closeBody()
		if n > 0 {
			return n, nil
		}
		return s.Read(p)
	}

	return n, err
}

// openWindow starts a ranged request at the current offset.
//
// It asks for a bounded window rather than everything to the end of the
// object. Requesting the whole suffix is what a naive implementation does, and
// it is wrong in a way that hides: ServeContent answering `Range: bytes=5-9`
// reads five bytes and closes the body, so the response looks perfect while the
// request behind it asked S3 for every byte from 5 to the end. On a 10 GiB
// file that is a 10 GiB transfer, charged and mostly discarded, to serve five
// bytes.
//
// The window has to be large enough that a straight-through download is not
// chopped into hundreds of requests, and small enough that a seek-and-peek
// costs little. Eight mebibytes is roughly one round trip's worth on a decent
// link.
func (s *RangeSeeker) openWindow() error {
	length := s.size - s.offset
	if length > rangeWindow {
		length = rangeWindow
	}

	body, err := s.backend.GetRange(s.ctx, s.key, s.offset, length)
	if err != nil {
		return err
	}

	s.body = body
	s.bodyOffset = s.offset
	s.remaining = length
	return nil
}

func (s *RangeSeeker) closeBody() {
	if s.body != nil {
		_ = s.body.Close()
		s.body = nil
	}
	s.remaining = 0
}

const rangeWindow = 8 << 20

func (s *RangeSeeker) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = s.offset + offset
	case io.SeekEnd:
		abs = s.size + offset
	default:
		return 0, fmt.Errorf("invalid whence %d", whence)
	}

	if abs < 0 {
		return 0, fmt.Errorf("negative position")
	}

	// Read decides whether the open body still fits. ServeContent seeks to the
	// end and back to size the content, and dropping the body here would request
	// every download twice.
	s.offset = abs
	return abs, nil
}

// Close releases the open body, if any. Safe to call more than once.
func (s *RangeSeeker) Close() error {
	if s.body == nil {
		return nil
	}

	err := s.body.Close()
	s.body = nil
	s.remaining = 0
	return err
}

// CanExpirePresignedURLs reports whether redirecting to this backend's
// presigned URLs is safe for content that must stop being reachable.
func CanExpirePresignedURLs(b Backend) bool {
	return b != nil && b.PresignedURLsExpire()
}

type Manager struct {
	mu             sync.RWMutex
	backends       map[model.StorageBackend]Backend
	defaultBackend model.StorageBackend
}

func NewManager(defaultBackend model.StorageBackend) *Manager {
	return &Manager{
		backends:       make(map[model.StorageBackend]Backend),
		defaultBackend: defaultBackend,
	}
}

func (m *Manager) RegisterBackend(backendType model.StorageBackend, backend Backend) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backends[backendType] = backend
}

func (m *Manager) UnregisterBackend(backendType model.StorageBackend) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.backends, backendType)
}

// ReplaceActiveBackend replaces a location's client and clears its previous
// slot if its type changed. A backend type has at most one active client.
func (m *Manager) ReplaceActiveBackend(previous, current model.StorageBackend, backend Backend) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.backends, previous)
	m.backends[current] = backend
}

func (m *Manager) GetBackend(backendType model.StorageBackend) Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[backendType]
}

func (m *Manager) GetDefaultBackend() Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[m.defaultBackend]
}

func (m *Manager) GetBackendForProject(project *model.Project) Backend {
	return m.GetBackend(project.StorageBackend)
}

// DefaultBackendName is the configured backend used when a project does not
// ask for one.
func (m *Manager) DefaultBackendName() model.StorageBackend {
	return m.defaultBackend
}

// IsConfigured reports whether a backend was actually set up at startup.
//
// A backend is a known enum value long before it is usable: "s3" is always a
// valid name, and is only a valid *destination* if a bucket was configured.
func (m *Manager) IsConfigured(backend model.StorageBackend) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.backends[backend]
	return ok
}

// Configured lists the usable backends, for error messages that tell someone
// what they can pick instead of only what they cannot.
func (m *Manager) Configured() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.backends))
	for name := range m.backends {
		out = append(out, string(name))
	}
	sort.Strings(out)
	return out
}

// AttachmentDisposition quotes filenames and uses RFC 2231 encoding for names
// outside ASCII. Unescaped quotes would turn part of the filename into header
// syntax.
func AttachmentDisposition(filename string) string {
	if filename == "" {
		return "attachment"
	}
	return mime.FormatMediaType("attachment", map[string]string{"filename": filename})
}
