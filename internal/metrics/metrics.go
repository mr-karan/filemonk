// Package metrics defines all Prometheus metrics for FileMonk.
package metrics

import (
	"net/http"
	"strings"
	"time"

	vm "github.com/VictoriaMetrics/metrics"
)

// Counter is re-exported so a caller can hold a metric resolved once, without
// taking on the metrics library as a direct dependency of its own.
type Counter = vm.Counter

var (
	// ─── HTTP ────────────────────────────────────────────────────────────────

	HTTPRequestsTotal = newCounterVec("filemonk_http_requests_total", "method", "path", "status")

	HTTPRequestDuration = newHistogramVec("filemonk_http_request_duration_seconds", latencySeconds, "method", "path")

	HTTPResponseSize = newHistogramVec("filemonk_http_response_size_bytes", responseBytes, "method", "path")

	// ─── Storage ─────────────────────────────────────────────────────────────

	StorageOperationDuration = newHistogramVec("filemonk_storage_operation_duration_seconds", latencySeconds, "backend", "operation")

	StorageOperationErrors = newCounterVec("filemonk_storage_operation_errors_total", "backend", "operation")

	StorageBytesTransferred = newCounterVec("filemonk_storage_bytes_transferred_total", "backend", "direction")

	// ─── Uploads ─────────────────────────────────────────────────────────────

	UploadOperations = newCounterVec("filemonk_upload_operations_total", "protocol", "action")

	ActiveUploads = newGauge("filemonk_active_uploads", nil)

	UploadBytesTotal = newCounter("filemonk_upload_bytes_total")

	ShareAccess = newCounterVec("filemonk_share_access_total", "result")

	SharePasswordAttempts = newCounterVec("filemonk_share_password_attempts_total", "result")

	AuthAttempts = newCounterVec("filemonk_auth_attempts_total", "method", "result")

	// ─── Audit ───────────────────────────────────────────────────────────────

	AuditLogsTotal = newCounter("filemonk_audit_logs_total")

	AuditLogsDropped = newCounter("filemonk_audit_logs_dropped_total")

	AuditQueueDepth = newGauge("filemonk_audit_queue_depth", nil)

	AuditLogWriteErrors = newCounter("filemonk_audit_log_write_errors_total")

	// Both should sit at zero. A non-zero value means the database and the
	// object store disagree about what exists, which is worth alerting on:
	// the first shows as data loss to a user, the second as unexplained
	// storage growth.
	ReconcilerMissingObjects = newGauge("filemonk_reconciler_missing_objects", nil)

	ReconcilerStalledUploads = newGauge("filemonk_reconciler_stalled_uploads", nil)

	// ReconcilerChecksumMismatches counts sampled files whose stored bytes do
	// not hash to the digest recorded when they were uploaded. Any non-zero
	// value is a corrupt file that still looks healthy in every listing.
	ReconcilerChecksumMismatches = newGauge("filemonk_reconciler_checksum_mismatches", nil)

	// PendingObjectDeletions is the queue of unreferenced objects waiting out
	// their grace period. A steady small number is normal — that is the queue
	// working. A number that only grows means the object reaper cannot reach
	// the store, and every one of those is storage being paid for.
	PendingObjectDeletions = newGauge("filemonk_pending_object_deletions", nil)

	// result, not status, and "failure", not "failed": one vocabulary across
	// every metric here, so a query written for one reads the same for the
	// rest. This was the only holdout, and an alert that guessed wrong at the
	// value simply matched nothing.
	JobExecutions = newCounterVec("filemonk_job_executions_total", "job", "result")

	// JobLeaseTakeovers counts jobs reclaimed from a holder whose lease
	// lapsed. The only way that happens is for the instance running the job to
	// have died mid-run, so any non-zero rate here is a report of instances
	// dying, not of ordinary scheduling.
	JobLeaseTakeovers = newCounterVec("filemonk_job_lease_takeovers_total", "job")

	JobDuration = newHistogramVec("filemonk_job_duration_seconds", jobSeconds, "job")

	// ─── Mail ────────────────────────────────────────────────────────────────
	//
	// Delivery happens on a worker after the request that triggered it has
	// answered, so a relay that accepts the connection and then rejects the
	// recipient fails where nobody is looking. These are the only signal that
	// an invitation never arrived.

	MailQueueDepth = newGauge("filemonk_mail_queue_depth", nil)

	MailDeliveries = newCounterVec("filemonk_mail_deliveries_total", "kind", "result")

	// MailDropped counts messages the queue refused outright — distinct from a
	// delivery that failed, because the reasons and the fixes differ.
	MailDropped = newCounterVec("filemonk_mail_dropped_total", "kind", "reason")

	MailDeliveryDuration = newHistogramVec("filemonk_mail_delivery_duration_seconds", latencySeconds, "kind")

	// ─── WebDAV ──────────────────────────────────────────────────────────────

	WebDAVRequestsTotal = newCounterVec("filemonk_webdav_requests_total", "method", "status")

	WebDAVRequestDuration = newHistogramVec("filemonk_webdav_request_duration_seconds", latencySeconds, "method")

	WebDAVBytesIn = newCounter("filemonk_webdav_bytes_in_total")

	WebDAVBytesOut = newCounter("filemonk_webdav_bytes_out_total")

	WebDAVPropfindChildren = newCounter("filemonk_webdav_propfind_children_total")
)

// newGauge and newCounter mirror the library constructors and record the name,
// so Declared covers the metrics that carry no labels as well as the vecs.
func newGauge(name string, f func() float64) *vm.Gauge {
	// The full name, labels and all, goes to the library — that is how this
	// library spells labels, and stripping them here would collide every
	// variant of one metric under a single registration. Only the record is
	// reduced to the bare name, which is what a rule refers to.
	declare(nameOnly(name))
	return vm.NewGauge(name, f)
}

func newCounter(name string) *vm.Counter {
	declare(nameOnly(name))
	return vm.NewCounter(name)
}

// nameOnly drops a label set baked into a metric name, which is how this
// library spells labels.
func nameOnly(name string) string {
	if i := strings.IndexByte(name, '{'); i >= 0 {
		return name[:i]
	}
	return name
}

// Handler serves the registered metrics in the Prometheus text format. Process
// and Go runtime metrics are included to match what the client library's
// default registry exposed.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		vm.WritePrometheus(w, true)
	})
}

// DBPoolStats is the slice of pgxpool.Stat this package reports.
//
// A struct of plain numbers rather than the pgxpool type, so the metrics
// package does not take on a database driver as a dependency for the sake of
// four gauges. The caller does the conversion; see RegisterDBPool.
type DBPoolStats struct {
	Acquired     int32
	Idle         int32
	Constructing int32
	Max          int32

	AcquireCount         int64
	EmptyAcquireCount    int64
	CanceledAcquireCount int64
	AcquireDuration      time.Duration
}

// RegisterDBPool exposes connection-pool health, read at scrape time.
//
// Callback gauges rather than a polling goroutine: pgxpool.Stat is a cheap
// snapshot of counters it already keeps, so there is nothing to sample on a
// timer and nothing to go stale between scrapes.
//
// These exist because three shipped alerts referred to pool metrics that were
// never implemented — they matched nothing and would have stayed silent through
// exactly the outage they name. Registered once at startup; calling it twice
// panics rather than silently double-counting.
func RegisterDBPool(stats func() DBPoolStats) {
	newGauge("filemonk_db_pool_connections{state=\"acquired\"}", func() float64 {
		return float64(stats().Acquired)
	})
	newGauge("filemonk_db_pool_connections{state=\"idle\"}", func() float64 {
		return float64(stats().Idle)
	})
	newGauge("filemonk_db_pool_connections{state=\"constructing\"}", func() float64 {
		return float64(stats().Constructing)
	})
	newGauge("filemonk_db_pool_max_connections", func() float64 {
		return float64(stats().Max)
	})

	// Counters exposed through gauges because pgx owns the counting. Their
	// values only ever increase, so rate() over them behaves as it should.
	newGauge("filemonk_db_pool_acquires_total{result=\"success\"}", func() float64 {
		s := stats()
		return float64(s.AcquireCount - s.CanceledAcquireCount)
	})
	newGauge("filemonk_db_pool_acquires_total{result=\"canceled\"}", func() float64 {
		return float64(stats().CanceledAcquireCount)
	})
	// An acquire that had to wait for a connection: the pool was empty at the
	// moment it was asked. Sustained growth here is saturation, and it is the
	// signal that arrives before request latency does.
	newGauge("filemonk_db_pool_acquires_total{result=\"empty\"}", func() float64 {
		return float64(stats().EmptyAcquireCount)
	})
	newGauge("filemonk_db_pool_acquire_duration_seconds_total", func() float64 {
		return stats().AcquireDuration.Seconds()
	})
}
