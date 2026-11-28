---
title: Monitoring
---

# Monitoring

FileMonk tells you three things: whether it is alive, whether it can serve,
and whether the database and the object store still agree about what exists.
The third is the one that matters, because everything on that list fails
silently. The service looks healthy while a file that lists will not open.

---

## 1. Health endpoints

Two checks with different jobs, both unauthenticated:

| Path | Answers | Checks |
|---|---|---|
| `/health` (or `/health/live`) | Is the process serving? | Nothing, returns `200 ok` with uptime if the router answers at all |
| `/health/ready` | Can it serve a request? | Database (a `Ping` with a 5-second timeout) and the default storage backend |

Use `/health/live` for restart probes: kill it if dead, leave it alone
otherwise. Use `/health/ready` to gate traffic: a server that cannot reach
its database or its object store should stop receiving requests, not stop
existing.

The readiness check is deliberately conservative about storage: it asks the
default backend whether a `.healthcheck/<timestamp>` key exists, and expects
the answer to be no. That exercises an actual round trip to the store without
writing anything, so a misconfigured endpoint or unreachable bucket makes
readiness fail even though the process is fine. That is exactly what you
want a load balancer to know.

```json
{
  "status": "ready",
  "version": "v0.2.0",
  "uptime": "72h15m3s",
  "checks": { "database": "healthy", "storage": "healthy" },
  "timestamp": "2026-11-28T09:41:12Z"
}
```

Unready is `503` with the failing check named in `checks`.

`version` is the git describe string the image was built with (`dev` in a
plain `go build`), so confirming which build is actually serving is one curl
rather than a log read.

---

## 2. The metrics endpoint

`GET /metrics` serves Prometheus text format, including Go runtime and
process metrics. It is enabled by `features.enable_metrics` (on by default in
the sample config) and its path can be moved with `features.metrics_path`.

There is no authentication on it. Put it behind the same network boundary
as the admin UI, or restrict it at the proxy.

```yaml
# prometheus.yml
scrape_configs:
  - job_name: filemonk
    static_configs:
      - targets: ["filemonk:8080"]
```

Histograms export explicit `le` buckets rather than VictoriaMetrics'
`vmrange`, so `histogram_quantile()` works in Prometheus and VictoriaMetrics
alike.

---

## 3. Metric inventory

Every metric the server exports, with its labels.

### HTTP

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_http_requests_total` | `method`, `path`, `status` | `status` is a bucket: `2xx`, `4xx`, and so on |
| `filemonk_http_request_duration_seconds` | `method`, `path` | Histogram |
| `filemonk_http_response_size_bytes` | `method`, `path` | Histogram, spans an API reply to a streamed download |

`path` is normalized before it becomes a label: UUID and numeric segments
become `:id`, so cardinality stays bounded. WebDAV requests are counted here
and in their own counters below.

### Storage

| Metric | Labels |
|---|---|
| `filemonk_storage_operation_duration_seconds` | `backend`, `operation` |
| `filemonk_storage_operation_errors_total` | `backend`, `operation` |
| `filemonk_storage_bytes_transferred_total` | `backend`, `direction` (`upload`/`download`) |

Both the S3 (`backend="s3"`) and local (`backend="local"`) storage backends
record these metrics across `put`, `get`, `get_range`, `delete`, `exists`, and
`copy` operations.

### Uploads and shares

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_upload_operations_total` | `protocol`, `action` | Actions: `created`, `completed`, `canceled`, `failure` |
| `filemonk_active_uploads` | none | Gauge. Sessions in flight |
| `filemonk_upload_bytes_total` | none | Bytes that landed as files |
| `filemonk_share_access_total` | `result` | `success`, `not_found`, `invalid_password`, `rate_limited` |
| `filemonk_share_password_attempts_total` | `result` | `success`, `failure`, `missing`, `rate_limited` |
| `filemonk_auth_attempts_total` | `method`, `result` | Methods: `password`, `invite`, `password_reset`, `refresh`. Results: `success`, `failure`, `rate_limited`, `account_cooldown`, `queue_full` |

### Audit

| Metric | Notes |
|---|---|
| `filemonk_audit_logs_total` | Entries accepted |
| `filemonk_audit_logs_dropped_total` | Entries lost after the buffer stays full for 100ms. Any non-zero value is worth an alert |
| `filemonk_audit_queue_depth` | Gauge |
| `filemonk_audit_log_write_errors_total` | The database refusing audit writes |

### Jobs

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_job_executions_total` | `job`, `result` | `success` / `failure` |
| `filemonk_job_duration_seconds` | `job` | Histogram with buckets out to 30m |
| `filemonk_job_lease_takeovers_total` | `job` | A job reclaimed from a holder whose lease lapsed. The only cause is the other instance dying mid-run |

The `job` label values are the six built-in jobs:

| Job | Schedule | What it does |
|---|---|---|
| `upload_cleanup` | every 5 min | Removes expired TUS upload sessions and completion receipts |
| `ttl_reaper` | every 15 min | Moves expired files to trash, expires trash past retention |
| `object_reaper` | every 5 min | Deletes objects whose 2-hour grace period has passed |
| `token_cleanup` | hourly | Removes expired refresh tokens |
| `job_run_cleanup` | daily 03:00 | Prunes job-run history (30 days) |
| `storage_reconciler` | every 30 min | The integrity check, see below |

### Data integrity (the silent-failure gauges)

| Metric | Means |
|---|---|
| `filemonk_reconciler_missing_objects` | File rows whose object is gone, lists, will not download |
| `filemonk_reconciler_stalled_uploads` | Upload sessions with no progress for over a day |
| `filemonk_reconciler_checksum_mismatches` | Sampled files whose bytes no longer hash to the digest recorded at upload |
| `filemonk_pending_object_deletions` | Objects queued for deletion, waiting out the grace period |

All four should sit at zero (deletions: a small steady number). Missing-object
and checksum scans walk live files and retained versions in content creation
order (`content_created_at, id`), skipping content written in the last
15 minutes so replaced content gets the same grace period as new files.
Checksum verification checks ten files per pass, skipping anything over
64 MiB. Both scans save their cursor and resume from there on the next pass,
and findings persist on the gauges until a clean full pass completes (rising
sooner if the current pass finds more). The job reports and never repairs a
mismatch: the correct bytes are not available to the job, and overwriting
either side would destroy what a restore needs.

### WebDAV

| Metric | Labels |
|---|---|
| `filemonk_webdav_requests_total` | `method`, `status` |
| `filemonk_webdav_request_duration_seconds` | `method` |
| `filemonk_webdav_bytes_in_total` / `filemonk_webdav_bytes_out_total` | none |
| `filemonk_webdav_propfind_children_total` | Entries returned by PROPFINDs |

### Database connection pool

Read straight off the pgx pool on scrape, so these are a snapshot rather than
a running tally. The two `_total` names are cumulative counters the pool keeps
itself, exposed as gauges for that reason.

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_db_pool_connections` | `state` (`acquired`, `idle`, `constructing`) | Sum is the current pool size |
| `filemonk_db_pool_max_connections` | none | The configured ceiling. `acquired` reaching it is saturation |
| `filemonk_db_pool_acquires_total` | `result` (`success`, `canceled`, `empty`) | `empty` means a caller waited for a free connection |
| `filemonk_db_pool_acquire_duration_seconds_total` | none | Total time spent waiting for a connection. Rate it against successful acquires for mean wait |

### Mail

Present whether or not a relay is configured. With none, the queue stays at
zero and nothing is delivered or dropped.

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_mail_queue_depth` | none | Gauge. A depth that does not drain means the relay is refusing or slow |
| `filemonk_mail_deliveries_total` | `kind`, `result` | What the worker saw when it talked to the relay |
| `filemonk_mail_dropped_total` | `kind`, `reason` | Never reached a relay at all. The one to alert on |
| `filemonk_mail_delivery_duration_seconds` | `kind` | Histogram |

---

## 4. Alerts

`deploy/prometheus/alerts.yml` ships with the server. Copy it to your
Prometheus rules directory and reference it:

```yaml
rule_files:
  - "alerts.yml"
```

The file has two halves, ranked by how they fail.

### The visible failures

These fire when the service is observably unwell, and an operator would
notice anyway. The alerts turn "users are complaining" into "a page at 02:00":

| Alert | Fires when |
|---|---|
| `FilemonkHighErrorRate` | 5xx above 5% of traffic for 2m (critical) |
| `FilemonkHighLatency` / `FilemonkVeryHighLatency` | P95 above 2s (warning) / P99 above 5s (critical) |
| `FilemonkStorageErrors` / `FilemonkStorageHighLatency` | Any storage operation error / P95 above 10s |
| `FilemonkDBPoolSaturation` | Connection pool above 90% utilized for 5m (warning) |
| `FilemonkDBPoolAcquireWait` / `FilemonkDBAcquireCanceled` | Acquisitions finding the pool empty above 1/s for 5m (warning) / any canceled acquisitions for 5m (warning) |
| `FilemonkJobFailures` / `FilemonkJobHighFailureRate` / `FilemonkJobStuck` | A job failing at all / failure rate above 10% / P95 duration above 5m |
| `FilemonkAuditDropping` | Audit entries dropped, the audit trail has holes (critical) |
| `FilemonkHighAuthFailureRate` | Auth failure rate above 30% for 5m (warning) |
| `FilemonkBruteForceAttempt` / `FilemonkSharePasswordBruteForce` | Above 10 failed auth attempts/s for 1m (critical) / above 5 failed share-password attempts/s for 1m (warning) |
| `FilemonkTooManyActiveUploads` | Above 100 concurrent upload sessions for 5m (warning) |
| `FilemonkUploadFailureRate` | Upload failure rate above 10% for 5m (warning) |
| `FilemonkHighMemory` / `FilemonkHighGoroutines` / `FilemonkInstanceDown` | Process-level health |

### The silent failures

The last group fires while everything above looks perfect, and is the reason
to install the file at all:

- `FilemonkFilesWithoutObjects` (`filemonk_reconciler_missing_objects > 0`,
  30m, critical). A file whose row exists but whose bytes do not. To the
  owner this is data loss, and nothing else reports it. The row looks
  perfectly healthy in every listing. The reconciler logs the storage keys at
  ERROR. The recovery path is a backup. The 30-minute delay exists because
  the reconciler already ignores files written in the last 15 minutes, so a
  value that survives this long is not an upload still settling.
- `FilemonkObjectDeletionsNotDraining` (`> 1000` for 1h, warning). The
  deletion queue is not draining. The reaper cannot reach the object store,
  and every entry is storage being paid for with nothing referencing it. A
  small steady number is the queue working. Only sustained growth matters.
- `FilemonkStalledFinalizingUploads` (`> 0` for 1h, warning). Upload
  sessions with no progress for over a day. The dangerous subset is sessions
  stuck mid-finalization: every byte is in storage and no file row was ever
  written, so the bytes are paid for and invisible. The reconciler logs those
  separately at ERROR.
- `FilemonkChecksumMismatch` (`> 0` for 5m, critical). A sampled file
  downloads, lists, and looks healthy everywhere. It is simply not the file
  that was uploaded. Nothing repairs these automatically, on purpose.
  Recover the file from a backup.

!!! note "This list once did not match the exporter"
    Three of the database-pool alerts once named metrics the exporter had
    not implemented yet, three alerts once selected `result="failed"` where
    the exporter writes `failure`, and one selected a label the upload
    counter does not carry. All seven are fixed in the shipped
    `alerts.yml`, and `internal/metrics/contract_test.go` now fails the
    build if a rule ever again names a metric or a label value this build
    does not export. Treat every alert in the two tables above as coverage,
    not aspiration.

---

## 5. Grafana dashboard

`deploy/grafana/filemonk-dashboard.json` is a ready dashboard: overview row
(request rate, P95, error rate, active uploads, audit drops), then rows for
HTTP, storage and jobs. Import it into Grafana (Dashboards → New → Import →
upload the JSON), point its `datasource` variable at your Prometheus, and it
renders against the metrics above.

It deliberately contains no data-integrity panels. The four gauges from
section 3 deserve to be alert rules and a row of stat panels you own, not a page you
scroll past. The expressions in section 4 are the place to start.

---

## 6. What the audit log tells you that metrics cannot

Metrics say that something happened. The audit log says who did it. Every
state change (uploads, downloads, renames, deletes, restores, purges, share
creation and access, membership and settings changes) is recorded
asynchronously with actor, action, project, resource and client IP.

Three places to read it:

- Admin UI, `/admin/audit`. Instance-wide, with filters for action family
  (`file`, `folder`, `project`, `share`, `member`, `settings`, `auth`), actor,
  project, resource, free-text search, and a date range. **Export CSV**
  downloads the filtered view as a spreadsheet.
- Project UI, `/p/{slug}/audit`. Paginated audit log for one project, linked
  from the project toolbar for members with `audit.read` (`admin` role by
  default).
- API, `GET /api/v1/projects/{slug}/audit`. One project's entries with
  `action`, `user_id`, `from`, `to`, `limit`, and `offset` filters, gated on
  `audit.read`.

Entries are written through a 10,000-slot buffer by a background writer. The
buffer makes writes non-blocking. The cost is that a database that stops
accepting audit rows will eventually drop them, which is exactly what
`filemonk_audit_logs_dropped_total` and `FilemonkAuditDropping` are for. An
instance where the audit log silently stops recording is an instance where
none of the answers above can be trusted.

What the audit log will not tell you is the content of what happened to the
bytes. That is the reconciler's job, and the two together are the full
picture.

---

## Known gaps

Deliberate, so they are not rediscovered as surprises.

A presigned redirect is not a download. An authenticated download of an
S3-backed file answers `307` with a signed URL, and the object goes from the
store to the browser without passing through FileMonk. So `file.download` in the
audit log means access was authorised and a URL was issued, not that bytes
arrived, not how many, and not whether the transfer completed. A signed URL can
also be replayed within its validity window and this instance will not see it.

Where completed-delivery evidence is required, it has to come from the object
store: S3 server access logging or CloudTrail data events, correlated by bucket
and key. Never log or persist the signed URL itself, it is a bearer credential
for that object. Downloads streamed through FileMonk (local backend, and share
links that proxy) are observed end to end and do not have this caveat.

Failed sign-ins, password reset requests, share-password failures, and
anonymous file-drop uploads count against separate allowances per client
address in each replica's process memory. Set `server.trusted_proxies` to the
proxies in front of FileMonk so each request uses the correct client address.
If a load balancer is missing from the list, all of its clients share one
allowance. Across multiple replicas, a client can spend one allowance on each
replica unless a shared reverse-proxy rate limiter sits in front.

`rate_limit.password_reset_requests` and `rate_limit.password_reset_request_window`
control the per-client allowance. Each account also has a separate cooldown to
protect its mailbox. Watch `filemonk_auth_attempts_total{result="rate_limited"}`
for rejected attempts and `filemonk_auth_attempts_total{method="password_reset",result="queue_full"}`
for requests dropped while the reset worker is busy. Both password reset outcomes
return the usual HTTP 202 response. Set a limit to `0` in the `rate_limit` config
section to disable it. The server logs a warning at boot for each disabled limit.

Mail is queued, not delivered. `filemonk_mail_deliveries_total{result}`
records what the worker saw when it talked to the relay. A relay that accepts a
message and then fails to deliver it is invisible here, as it is to any sender.
`filemonk_mail_dropped_total` is the one to alert on: a message the queue refused
outright never reached a relay at all.

Per-query database timing does not exist. Pool health does
(`filemonk_db_pool_*`), which covers saturation and acquisition pressure, the
things that degrade a whole instance. Statement-level latency would mean
labelling by a reviewed operation name, never by SQL text, table, or any
identifier. Until there is a question that needs it, `pg_stat_statements` on
the database answers the same thing without adding cardinality here.

### Metric conventions

Two conventions govern every metric here. `TestResultLabelVocabularyIsConsistent`
in `internal/metrics/contract_test.go` enforces the first one automatically:

- Outcome labels are `result`, and their values are `success`, `failure`, or a
  named rejection (`rate_limited`, `account_cooldown`, `not_found`,
  `invalid_password`, `queue_full`). Seven shipped alerts once failed
  silently: three named database-pool metrics the exporter had not
  implemented yet, three selected `result="failed"` against an exporter that
  says `failure`, and one selected a label the upload counter does not
  carry. `TestShippedRulesReferenceRealMetrics` catches the first kind now,
  and `TestResultLabelVocabularyIsConsistent` catches the other two.

The second convention has no automated check, so review for it by hand:

- No label may carry identity, a resource ID, a path, an address, or an error
  string. Per-user and per-resource questions belong in the audit log, which
  is built for them. A metric label is a time series forever.

`TestShippedRulesReferenceRealMetrics` checks every metric named in
`deploy/prometheus/alerts.yml` and the Grafana dashboard against what this build
actually declares, so a rule cannot ship against a metric that does not exist.
