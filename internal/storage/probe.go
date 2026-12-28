package storage

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Probe reports whether a store answers. It looks for an object that does not
// exist, so it writes nothing.
func Probe(ctx context.Context, backend Backend) error {
	if backend == nil {
		return errors.New("storage backend not configured")
	}
	exists, err := backend.Exists(ctx, fmt.Sprintf(".healthcheck/%d", time.Now().UnixNano()))
	if err != nil {
		return err
	}
	if exists {
		return errors.New("storage healthcheck key unexpectedly exists")
	}
	return nil
}

// Space is the room on a disk, as FileMonk's own user sees it.
type Space struct {
	FreeBytes  int64
	TotalBytes int64
}

// SpaceReporter is a backend on a disk with a known size.
type SpaceReporter interface {
	Space() (Space, error)
}
