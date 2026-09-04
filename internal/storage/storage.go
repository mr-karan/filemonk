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

// Backend represents a storage backend
type Backend interface {
	// Put stores a file
	Put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error

	// Get retrieves a file
	Get(ctx context.Context, key string) (io.ReadCloser, error)

	// Delete removes a file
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

	// Exists checks if a file exists
	Exists(ctx context.Context, key string) (bool, error)

	// Copy copies a file to a new key
	Copy(ctx context.Context, srcKey, dstKey string) error
}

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
// Reads are lazy: no request is made until the first Read, and a Seek simply
// discards the open body so the next Read starts a new ranged request. That
// suits how clients actually behave — seek, read a little, seek again — and
// costs one request per seek rather than one per byte.
func NewRangeSeeker(ctx context.Context, b RangeReader, key string, size int64) *RangeSeeker {
	return &RangeSeeker{ctx: ctx, backend: b, key: key, size: size}
}

// RangeSeeker is the ReadSeeker returned by NewRangeSeeker.
type RangeSeeker struct {
	ctx     context.Context
	backend RangeReader
	key     string
	size    int64

	offset int64
	body   io.ReadCloser
	// remaining counts down the bytes left in the open window, so a window
	// that runs out can be told apart from the end of the object.
	remaining int64
}

func (s *RangeSeeker) Read(p []byte) (int, error) {
	if s.offset >= s.size {
		return 0, io.EOF
	}

	if s.body == nil {
		if err := s.openWindow(); err != nil {
			return 0, err
		}
	}

	n, err := s.body.Read(p)
	s.offset += int64(n)
	s.remaining -= int64(n)

	// A finished window is not the end of the object. Close it and let the
	// next Read open the following one, so a caller reading straight through
	// sees a continuous stream.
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

// rangeWindow bounds how much one ranged request fetches. See openWindow.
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

	// Only drop the open body when the position actually moves. ServeContent
	// seeks to 0 before serving from 0, and re-requesting for that would double
	// every download.
	if abs != s.offset {
		s.closeBody()
		s.offset = abs
	}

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

// ExpiringPresigner is implemented by backends whose presigned URLs genuinely
// stop working once the requested lifetime elapses.
//
// GetPresignedURL takes an expiry, but taking one is not the same as honouring
// it: the local backend builds a static path under a configured base URL and
// ignores the duration entirely. A caller that redirects to such a URL is
// handing out a permanent, unauthenticated link to the object — one that
// outlives link expiry, revocation, and the share kill switch, because none of
// those are consulted again once the browser has the URL.
//
// Backends that cannot expire a URL simply do not implement this, and callers
// for whom the lifetime is a security property must check before redirecting.
type ExpiringPresigner interface {
	PresignedURLsExpire() bool
}

// CanExpirePresignedURLs reports whether redirecting to this backend's
// presigned URLs is safe for content that must stop being reachable.
func CanExpirePresignedURLs(b Backend) bool {
	e, ok := b.(ExpiringPresigner)
	return ok && e.PresignedURLsExpire()
}

// CompletedPart represents a completed multipart part
type CompletedPart struct {
	PartNumber int32
	ETag       string
}

// MultipartBackend is a storage backend that supports multipart uploads.
// AbortMultipartUpload is idempotent. Callers must treat an absent upload as
// success so they can retry cleanup after an uncertain database transaction.
// They must still return other storage errors.
type MultipartBackend interface {
	// CreateMultipartUpload starts a multipart upload and returns an upload ID
	CreateMultipartUpload(ctx context.Context, key string, contentType string) (string, error)

	// UploadPart uploads a single part and returns its ETag
	UploadPart(ctx context.Context, key string, uploadID string, partNumber int32, reader io.Reader, size int64) (string, error)

	// CompleteMultipartUpload completes a multipart upload
	CompleteMultipartUpload(ctx context.Context, key string, uploadID string, parts []CompletedPart) error

	// AbortMultipartUpload aborts a multipart upload
	AbortMultipartUpload(ctx context.Context, key string, uploadID string) error
}

// Manager manages storage backends
type Manager struct {
	mu             sync.RWMutex
	backends       map[model.StorageBackend]Backend
	defaultBackend model.StorageBackend
}

// NewManager creates a new storage manager
func NewManager(defaultBackend model.StorageBackend) *Manager {
	return &Manager{
		backends:       make(map[model.StorageBackend]Backend),
		defaultBackend: defaultBackend,
	}
}

// RegisterBackend registers a storage backend
func (m *Manager) RegisterBackend(backendType model.StorageBackend, backend Backend) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backends[backendType] = backend
}

// GetBackend returns a storage backend by type
func (m *Manager) GetBackend(backendType model.StorageBackend) Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[backendType]
}

// GetDefaultBackend returns the default storage backend
func (m *Manager) GetDefaultBackend() Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backends[m.defaultBackend]
}

// GetBackendForProject returns the appropriate backend for a project
// GetBackendForProject returns the backend a project's files live on.
//
// The fallback to the default is a safety net, not a feature, and it is only
// safe because nothing is allowed to reach here with an unconfigured backend:
// project creation refuses one (see IsConfigured) and startup refuses to run
// if any existing project names one. Without those two checks this line
// silently wrote a project's files to local disk while the project record said
// S3 — which does not fail, it just puts the data somewhere nobody will look
// for it.
func (m *Manager) GetBackendForProject(project *model.Project) Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if backend, ok := m.backends[project.StorageBackend]; ok {
		return backend
	}
	return m.backends[m.defaultBackend]
}

// DefaultBackendName is the backend a project gets when it does not ask for
// one. Exposed because the choice belongs to configuration, and the alternative
// — every caller hardcoding a name — is how storage.default_backend came to be
// a setting that changed nothing.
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

// AttachmentDisposition spells a Content-Disposition header for a download.
//
// Built with mime.FormatMediaType rather than by concatenation, which is what
// the handlers used to do: a filename containing a quote closed the parameter
// early and the rest of the name became syntax. FormatMediaType quotes and,
// for anything outside ASCII, RFC 2231-encodes it — so a file named in Hindi
// or with an apostrophe arrives with the name it was uploaded under.
func AttachmentDisposition(filename string) string {
	if filename == "" {
		return "attachment"
	}
	return mime.FormatMediaType("attachment", map[string]string{"filename": filename})
}
