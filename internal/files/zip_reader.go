package files

import (
	"bytes"
	"context"
	"io"
	"sync"

	"golang.org/x/sync/semaphore"

	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	// zipReadAhead includes the entry being written, so one download holds at
	// most 1 MiB of file data.
	zipReadAhead        = 4
	maxZIPReadAheadSize = 256 << 10

	// A slow client keeps its entries in memory until it reads them, so all
	// downloads share one budget. An entry that does not fit in what is left
	// is opened in its turn.
	zipReadAheadBudgetBytes = 32 << 20
)

var zipReadAheadBudget = semaphore.NewWeighted(zipReadAheadBudgetBytes)

// ZIPReader opens the files of a ZIP in order. Small S3 objects are fetched a
// few ahead, because the wait for each response is longer than its transfer.
type ZIPReader struct {
	ctx     context.Context
	cancel  context.CancelFunc
	entries []ZIPEntry
	next    int
	ahead   map[int]<-chan []byte
	fetches sync.WaitGroup
}

func (z ZIP) Reader(ctx context.Context) *ZIPReader {
	ctx, cancel := context.WithCancel(ctx)
	return &ZIPReader{ctx: ctx, cancel: cancel, entries: z.Entries, ahead: make(map[int]<-chan []byte)}
}

// Open must be called with increasing indexes, after the previous file is closed.
func (r *ZIPReader) Open(i int) (io.ReadCloser, error) {
	r.release(i)
	// The first file can still fail the whole request, so nothing is fetched
	// ahead until the response has started.
	if i > 0 {
		for r.next = max(r.next, i); r.next < min(i+zipReadAhead, len(r.entries)); r.next++ {
			r.fetch(r.next)
		}
	}
	if fetched, ok := r.ahead[i]; ok {
		if data := <-fetched; data != nil && r.ctx.Err() == nil {
			return io.NopCloser(bytes.NewReader(data)), nil
		}
	}
	return r.entries[i].open(r.ctx)
}

func (r *ZIPReader) fetch(i int) {
	entry := r.entries[i]
	if _, ok := entry.backend.(*storage.S3Backend); !ok || entry.size > maxZIPReadAheadSize || !zipReadAheadBudget.TryAcquire(entry.size) {
		return
	}
	fetched := make(chan []byte, 1)
	r.ahead[i] = fetched
	r.fetches.Go(func() { fetched <- entry.fetch(r.ctx) })
}

func (r *ZIPReader) release(before int) {
	for i := range r.ahead {
		if i < before {
			delete(r.ahead, i)
			zipReadAheadBudget.Release(r.entries[i].size)
		}
	}
}

// Close stops the fetches that are still running and waits for them.
func (r *ZIPReader) Close() {
	r.cancel()
	r.fetches.Wait()
	r.release(len(r.entries))
}

// fetch returns nil unless the object was read cleanly and has the recorded
// size. The caller then opens it in its turn, which reports any failure where
// it belongs in the archive.
func (e ZIPEntry) fetch(ctx context.Context) []byte {
	body, err := e.backend.Get(ctx, e.key)
	if err != nil {
		return nil
	}
	defer func() { _ = body.Close() }()
	data := bytes.NewBuffer(make([]byte, 0, e.size+1+bytes.MinRead))
	if n, err := data.ReadFrom(io.LimitReader(body, e.size+1)); err != nil || n != e.size {
		return nil
	}
	return data.Bytes()
}
