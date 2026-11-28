package storage

import (
	"io"
	"time"

	"github.com/mr-karan/filemonk/internal/metrics"
)

func observeOperation(backend, op string, start time.Time, err error) {
	metrics.StorageOperationDuration.WithLabelValues(backend, op).Update(time.Since(start).Seconds())
	if err != nil {
		metrics.StorageOperationErrors.WithLabelValues(backend, op).Inc()
	}
}

// countingReadCloser reports how much of an object actually reached the caller.
// Counting on the way out rather than trusting ContentLength is the point: a
// download abandoned halfway still cost what it moved.
type countingReadCloser struct {
	io.ReadCloser
	counter *metrics.Counter
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.counter.Add(n)
	}
	return n, err
}
