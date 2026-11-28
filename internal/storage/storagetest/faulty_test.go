package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/mr-karan/filemonk/internal/storage"
)

// TestFaultInjection checks the double itself, and the invariants the code
// above it depends on when storage misbehaves. These are the drills the
// production audit asked for: what survives when object storage fails at the
// worst moment.
func TestFaultInjection(t *testing.T) {
	ctx := context.Background()

	newBackend := func(t *testing.T) *FaultyBackend {
		t.Helper()
		inner, err := storage.NewLocalBackend(t.TempDir())
		if err != nil {
			t.Fatalf("failed to create backend: %v", err)
		}
		return NewFaultyBackend(inner)
	}

	t.Run("an armed Put fails and stores nothing", func(t *testing.T) {
		b := newBackend(t)
		b.FailNext("Put", 1)

		err := b.Put(ctx, "doc.txt", bytes.NewBufferString("content"), 7, "text/plain")
		if !errors.Is(err, ErrInjected) {
			t.Fatalf("Put error = %v, want ErrInjected", err)
		}

		// A failed write must not leave a partial object behind: callers
		// treat "error" as "nothing was stored".
		exists, err := b.Exists(ctx, "doc.txt")
		if err != nil {
			t.Fatalf("Exists failed: %v", err)
		}
		if exists {
			t.Error("a failed Put left an object behind")
		}
	})

	t.Run("faults are consumed, not permanent", func(t *testing.T) {
		b := newBackend(t)
		b.FailNext("Put", 1)

		if err := b.Put(ctx, "a.txt", bytes.NewBufferString("one"), 3, ""); !errors.Is(err, ErrInjected) {
			t.Fatalf("first Put should fail, got %v", err)
		}
		if err := b.Put(ctx, "a.txt", bytes.NewBufferString("one"), 3, ""); err != nil {
			t.Fatalf("second Put should succeed, got %v", err)
		}

		if got := b.Calls("Put"); got != 2 {
			t.Errorf("Calls(Put) = %d, want 2", got)
		}
	})

	t.Run("a failed Put drains the body", func(t *testing.T) {
		b := newBackend(t)
		b.FailNext("Put", 1)

		body := bytes.NewBufferString("a request body that must be consumed")
		_ = b.Put(ctx, "drained.txt", body, int64(body.Len()), "")

		// A real backend failing mid-transfer has already read the request.
		// Leaving it unread would desynchronise a keep-alive connection.
		if body.Len() != 0 {
			t.Errorf("%d bytes left unread; a failed transfer must still drain", body.Len())
		}
	})

	t.Run("a failed Delete leaves the object readable", func(t *testing.T) {
		b := newBackend(t)

		if err := b.Put(ctx, "keep.txt", bytes.NewBufferString("still here"), 10, ""); err != nil {
			t.Fatalf("setup Put failed: %v", err)
		}

		b.FailNext("Delete", 1)
		if err := b.Delete(ctx, "keep.txt"); !errors.Is(err, ErrInjected) {
			t.Fatalf("Delete error = %v, want ErrInjected", err)
		}

		// The caller must be able to tell a failed delete from a successful
		// one — otherwise a row gets removed while its bytes remain.
		r, err := b.Get(ctx, "keep.txt")
		if err != nil {
			t.Fatalf("object should survive a failed Delete: %v", err)
		}
		defer func() { _ = r.Close() }()

		got, _ := io.ReadAll(r)
		if string(got) != "still here" {
			t.Errorf("content = %q, want %q", got, "still here")
		}
	})

	t.Run("a vanished object surfaces as an error, not empty content", func(t *testing.T) {
		b := newBackend(t)

		if err := b.Put(ctx, "gone.txt", bytes.NewBufferString("data"), 4, ""); err != nil {
			t.Fatalf("setup Put failed: %v", err)
		}

		b.FailNext("Get", 1)
		if _, err := b.Get(ctx, "gone.txt"); !errors.Is(err, ErrInjected) {
			t.Fatalf("Get error = %v, want ErrInjected", err)
		}

		// Silently serving zero bytes would look like a truncated file to a
		// caller; an error is the only honest answer.
		r, err := b.Get(ctx, "gone.txt")
		if err != nil {
			t.Fatalf("Get should recover after the fault: %v", err)
		}
		_ = r.Close()
	})
}

func TestFaultyBackendReadsRanges(t *testing.T) {
	inner, err := storage.NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.Put(t.Context(), "alphabet", bytes.NewBufferString("abcdef"), 6, ""); err != nil {
		t.Fatal(err)
	}
	wrapped := NewFaultyBackend(inner)
	rangeReader, ok := any(wrapped).(storage.RangeReader)
	if !ok {
		t.Fatal("the fault wrapper hid ranged reads")
	}
	reader, err := rangeReader.GetRange(t.Context(), "alphabet", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Errorf("close range reader: %v", err)
		}
	}()
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "cde" {
		t.Fatalf("range read = %q, %v", got, err)
	}
}
