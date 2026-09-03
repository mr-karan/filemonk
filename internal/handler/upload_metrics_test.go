package handler

import (
	"testing"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/metrics"
)

func TestUploadMetricsLocalCompletionAccountsOnce(t *testing.T) {
	accounting := uploadMetrics{}
	id := uuid.New()
	completedBefore := metrics.UploadOperations.WithLabelValues("tus", "completed").Get()
	bytesBefore := metrics.UploadBytesTotal.Get()
	activeBefore := metrics.ActiveUploads.Get()

	accounting.created(id)
	accounting.completed(id, 123)
	accounting.completed(id, 123)

	if got := metrics.UploadOperations.WithLabelValues("tus", "completed").Get() - completedBefore; got != 1 {
		t.Fatalf("completed metric delta = %d, want 1", got)
	}
	if got := metrics.UploadBytesTotal.Get() - bytesBefore; got != 123 {
		t.Fatalf("upload byte metric delta = %d, want 123", got)
	}
	if got := metrics.ActiveUploads.Get() - activeBefore; got != 0 {
		t.Fatalf("active upload gauge delta = %v, want 0", got)
	}
}

func TestUploadMetricsCancellationAccountsOnce(t *testing.T) {
	accounting := uploadMetrics{}
	id := uuid.New()
	canceledBefore := metrics.UploadOperations.WithLabelValues("tus", "canceled").Get()
	completedBefore := metrics.UploadOperations.WithLabelValues("tus", "completed").Get()
	bytesBefore := metrics.UploadBytesTotal.Get()
	activeBefore := metrics.ActiveUploads.Get()

	accounting.created(id)
	accounting.discarded(id)
	accounting.discarded(id)

	if got := metrics.UploadOperations.WithLabelValues("tus", "canceled").Get() - canceledBefore; got != 1 {
		t.Fatalf("canceled metric delta = %d, want 1", got)
	}
	if got := metrics.UploadOperations.WithLabelValues("tus", "completed").Get() - completedBefore; got != 0 {
		t.Fatalf("completed metric delta = %d, want 0", got)
	}
	if got := metrics.UploadBytesTotal.Get() - bytesBefore; got != 0 {
		t.Fatalf("upload byte metric delta = %d, want 0", got)
	}
	if got := metrics.ActiveUploads.Get() - activeBefore; got != 0 {
		t.Fatalf("active upload gauge delta = %v, want 0", got)
	}
}
