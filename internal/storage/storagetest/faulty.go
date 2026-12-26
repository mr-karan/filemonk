package storagetest

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/mr-karan/filemonk/internal/storage"
)

var ErrInjected = errors.New("injected storage failure")

// FaultyBackend wraps a Backend and fails chosen operations on demand.
//
// Object storage fails in ways a happy-path test never reaches: a Put that
// errors after bytes are on the wire, a Delete that silently does nothing, a
// Get that disappears an object another request just wrote. This makes those
// reachable in a test, so the code above can be checked for what it leaves
// behind — an orphaned object, a row pointing at nothing, a session that can
// never finalize.

type FaultyBackend struct {
	storage.Backend

	mu       sync.Mutex
	failures map[string]int
	calls    map[string]int
	delays   map[string]time.Duration
}

func NewFaultyBackend(inner storage.Backend) *FaultyBackend {
	return &FaultyBackend{
		Backend:  inner,
		failures: make(map[string]int),
		calls:    make(map[string]int),
		delays:   make(map[string]time.Duration),
	}
}

// Delay makes every call to op pause for d first, so a test can hold an
// operation open longer than the code under test is willing to wait.
func (f *FaultyBackend) Delay(op string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delays[op] = d
}

// FailNext arms the next n calls to op ("Put", "Get", "Delete", "Copy",
// "Exists", "List") to return ErrInjected.
func (f *FaultyBackend) FailNext(op string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[op] = n
}

func (f *FaultyBackend) Calls(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

func (f *FaultyBackend) shouldFail(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls[op]++
	if delay := f.delays[op]; delay > 0 {
		f.mu.Unlock()
		time.Sleep(delay)
		f.mu.Lock()
	}

	if f.failures[op] > 0 {
		f.failures[op]--
		return true
	}

	return false
}

func (f *FaultyBackend) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if f.shouldFail("Put") {
		// Drain the reader first: a real backend that fails mid-transfer has
		// already consumed the request body, and callers must cope with that.
		_, _ = io.Copy(io.Discard, r)
		return ErrInjected
	}
	return f.Backend.Put(ctx, key, r, size, contentType)
}

func (f *FaultyBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if f.shouldFail("Get") {
		return nil, ErrInjected
	}
	return f.Backend.Get(ctx, key)
}

func (f *FaultyBackend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if f.shouldFail("GetRange") {
		return nil, ErrInjected
	}
	return f.Backend.GetRange(ctx, key, offset, length)
}

func (f *FaultyBackend) Delete(ctx context.Context, key string) error {
	if f.shouldFail("Delete") {
		return ErrInjected
	}
	return f.Backend.Delete(ctx, key)
}

func (f *FaultyBackend) Exists(ctx context.Context, key string) (bool, error) {
	if f.shouldFail("Exists") {
		return false, ErrInjected
	}
	return f.Backend.Exists(ctx, key)
}

func (f *FaultyBackend) Copy(ctx context.Context, srcKey, dstKey string) error {
	if f.shouldFail("Copy") {
		return ErrInjected
	}
	return f.Backend.Copy(ctx, srcKey, dstKey)
}

func (f *FaultyBackend) List(ctx context.Context, fn func([]storage.Object) error) error {
	if f.shouldFail("List") {
		return ErrInjected
	}
	return f.Backend.List(ctx, fn)
}

func (f *FaultyBackend) GetPresignedURL(ctx context.Context, key, downloadName string, expiry time.Duration) (string, error) {
	if f.shouldFail("GetPresignedURL") {
		return "", ErrInjected
	}
	return f.Backend.GetPresignedURL(ctx, key, downloadName, expiry)
}
