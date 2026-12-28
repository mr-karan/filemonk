---
title: Monitoring
description: >-
  Health checks, Prometheus metrics, shipped alert rules, a Grafana dashboard, and
  the audit log for a FileMonk server.
---

# Monitoring

A file server can look healthy while a file it lists no longer opens. Load the
[alert rules](#alerts) that ship with FileMonk, because some of them watch for
exactly that.

## Health checks

| Path | Answers | Use it to |
|---|---|---|
| `/health/live`, or `/health` | The process responds | Restart a dead process |
| `/health/ready` | The database and the default storage respond | Decide whether to send traffic |

Neither needs a token. `/health/ready` answers `503` when a check fails and names
it:

```json
{
  "status": "ready",
  "version": "0.1.4",
  "uptime": "72h15m3s",
  "checks": { "database": "healthy", "storage": "healthy" },
  "timestamp": "2026-11-28T09:41:12Z"
}
```

The storage check looks for an object that does not exist, so it reaches the store
and writes nothing.

## Status page

**Administration > Status** answers four questions: is anything broken, is there
enough room, what takes the space, and who uses it. Only administrators can open it.

| Part | Shows |
|---|---|
| Health | "Everything is working", or a list of problems with a link to the page that helps |
| Server | Version, memory, CPU, and uploads in progress |
| Database | Size, connections, and the largest tables with their indexes |
| Storage | Current files, old versions, trash, files added in 30 days, the largest projects, and each storage location |
| Activity | People who used files, uploads, downloads, agent actions in the last 7 days, and the apps connected now |
| People | How many accounts can sign in, signed in lately, never did, wait for approval, or are deactivated, and the five people whose files use the most space |

Health lists a problem when:

- the database or a storage location does not answer
- a background job failed on its last run
- a file has missing or damaged content, or could not be checked
- a deleted file cannot be removed from storage
- an audit entry was lost or an email was not sent since the server started
- the local disk, a project, or a personal workspace is more than 90% full

The page shows totals only. What one person opened or downloaded is in the
[audit log](#the-audit-log).

Totals are at most one minute old. Health and Server are read when the page opens.
With more than one server, the Server part, the database connections, and the lost
entries and emails are those of the server that answered.

`GET /api/v1/admin/status` returns the same data.

## Metrics

`GET /metrics` serves Prometheus metrics. It is on by default and needs no token,
so do not leave it open to the internet. Either block the path at your proxy, or
give metrics their own listener:

```huml
features::
  metrics_addr: "0.0.0.0:9100"
```

The public server then stops serving them. Publish that port only on the network
that Prometheus uses, and scrape it:

```yaml
scrape_configs:
  - job_name: filemonk
    static_configs:
      - targets: ["filemonk:9100"]
```

`features.metrics_path` changes the path, and `features.enable_metrics` turns
metrics off.

## Alerts

[`deploy/prometheus/alerts.yml`](https://github.com/mr-karan/filemonk/blob/main/deploy/prometheus/alerts.yml)
has the rules. Copy it to your Prometheus server and name it under `rule_files`.
Take the file from the tag of the release you run, so that the metric names match.

### Problems that nobody would notice

These fire while the server looks fine. Treat the critical ones as lost data until
you know otherwise.

| Alert | Severity | What it means and what to do |
|---|---|---|
| `FilemonkFilesWithoutObjects` | Critical | A file is listed but its contents are missing. The log names the file and project IDs at `ERROR`. With local storage and several replicas, check first that every replica mounts the same shared filesystem. Otherwise restore it from a [backup](backups.md). |
| `FilemonkChecksumMismatch` | Critical | The contents of a file changed after the upload. FileMonk does not repair it. Restore it from a backup. |
| `FilemonkObjectDeletionsNotDraining` | Warning | More than 1,000 deletions have waited for an hour. Check that FileMonk can delete from the store. |
| `FilemonkStalledFinalizingUploads` | Warning | An upload has made no progress for a day. If the log says that all bytes arrived, they use storage without a file. |
| `FilemonkUnknownObjects` | Warning | Storage has objects that the database does not know, usually after an older database was restored. The log names them. Nothing deletes them. |

### Problems that people would notice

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

## Grafana dashboard

Import
[`deploy/grafana/filemonk-dashboard.json`](https://github.com/mr-karan/filemonk/blob/main/deploy/grafana/filemonk-dashboard.json)
and choose your Prometheus data source. It shows traffic, errors, latency, storage,
and jobs. It has no panels for the silent problems above, so rely on the
alerts for those.

## The audit log

Metrics show that something happened. The audit log shows who did it: uploads,
downloads, renames, deletions, restores, shares, membership, teams, and settings.

![The instance audit log, with filters above a list of actions, files, projects, people, and addresses](../screenshots/09-admin-audit.png){ width="1760" height="1038" }

- **Administration > Audit log** covers the instance. You can filter it and select
  **Export CSV**.
- **Audit log** in a project covers that project. It needs the `audit.read`
  permission, which project administrators have.
- `GET /api/v1/projects/{slug}/audit` returns the same entries as JSON.

A change is saved together with its entry. If the entry cannot be written, the change
fails and nothing has changed. This includes changes that remove access: removing a
member, revoking a link or a token, changing or resetting a password, deleting a
user, and taking away administrator rights. Signing out always works.

FileMonk writes the other entries, such as downloads, sign-ins, and sign-outs, in the
background through a buffer of 10,000. If the database stops accepting them, the
buffer fills and entries are lost. The `FilemonkAuditDropping` alert reports this.

!!! note "A download entry means that access was given"
    For files on S3, FileMonk redirects the browser to the store and does not see
    the transfer. `file.download` therefore records that FileMonk issued an
    address, not that the file arrived. If you need proof of delivery, turn on
    access logging in the store. Never log the signed address, because it opens the
    file.

## All metrics

### Files and storage

| Metric | Meaning |
|---|---|
| `filemonk_reconciler_missing_objects` | Files whose contents are missing |
| `filemonk_reconciler_checksum_mismatches` | Files whose contents no longer match the checksum |
| `filemonk_reconciler_stalled_uploads` | Uploads with no progress for more than a day |
| `filemonk_reconciler_unknown_objects` | Stored objects that the database does not know |
| `filemonk_pending_object_deletions` | Deleted contents waiting to be removed from storage |

The first four should be zero. The last one should be small and steady. The checks
cover [part of the storage on each run](../features/storage.md#integrity-checks),
and a finding stays until a full pass finds nothing. The next pass over the checksums
or the stored objects can be 7 days away. To start it now, run `storage_reconciler` under
**Administration > Jobs**.

| Metric | Labels |
|---|---|
| `filemonk_storage_operation_duration_seconds` | `backend`, `operation` |
| `filemonk_storage_operation_errors_total` | `backend`, `operation` |
| `filemonk_storage_bytes_transferred_total` | `backend`, `direction` (`upload`/`download`) |

`operation` is `put`, `get`, `get_range`, `delete`, `exists`, `copy`, or `list`.
`backend` is `s3` or `local`.

### HTTP

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_http_requests_total` | `method`, `path`, `status` | `status` is a bucket: `2xx`, `4xx`, and so on |
| `filemonk_http_request_duration_seconds` | `method`, `path` | Histogram |
| `filemonk_http_response_size_bytes` | `method`, `path` | Histogram of bytes sent, after compression. Spans an API reply to a streamed download |

In `path`, an ID becomes `:id`.

### Uploads, sharing, and sign-in

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_upload_operations_total` | `protocol`, `action` | Actions: `created`, `completed`, `canceled`, `failure` |
| `filemonk_active_uploads` | none | Gauge. Sessions in flight |
| `filemonk_upload_bytes_total` | none | Bytes that landed as files |
| `filemonk_share_access_total` | `result` | `success`, `not_found`, `invalid_password`, `rate_limited` |
| `filemonk_share_password_attempts_total` | `result` | `success`, `failure`, `missing`, `rate_limited` |
| `filemonk_auth_attempts_total` | `method`, `result` | Methods: `password`, `invite`, `password_reset`, `refresh`, `oidc`. Results: `success`, `failure`, `denied`, `rate_limited`, `account_cooldown`, `queue_full` |

### Background jobs

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_job_executions_total` | `job`, `result` | `success` / `failure` |
| `filemonk_job_duration_seconds` | `job` | Histogram with buckets out to 30m |
| `filemonk_job_lease_takeovers_total` | `job` | A job reclaimed from a holder whose lease lapsed. The only cause is the other instance dying mid-run |

| Job | Runs | What it does |
|---|---|---|
| `upload_cleanup` | every 5 min | Removes expired TUS upload sessions and completion receipts |
| `ttl_reaper` | every 15 min | Moves expired files to trash, expires trash past retention |
| `object_reaper` | every 5 min | Deletes objects whose 2-hour grace period has passed |
| `token_cleanup` | hourly | Removes expired refresh tokens |
| `job_run_cleanup` | daily 03:00 | Prunes job-run history (30 days) |
| `file_ttl_backfill` | on request | Applies the maximum lifetime to existing files |
| `file_drop_mail` | every minute | Emails people when files arrive in their file drop |
| `folder_watch_mail` | every minute | Emails people about new files in folders they watch |
| `token_expiry_mail` | every 5 min | Warns people whose access token expires within 7 days |
| `storage_warning_mail` | every 10 min | Warns project administrators when storage is 90% full |
| `webhook_delivery` | every minute | Sends file and folder changes to webhooks, if they are enabled |
| `webhook_cleanup` | daily 03:00 | Removes webhook history older than 30 days |
| `storage_reconciler` | every 30 min | The [integrity check](../features/storage.md#integrity-checks) |

### Audit log

| Metric | Meaning |
|---|---|
| `filemonk_audit_logs_total` | Entries accepted |
| `filemonk_audit_logs_dropped_total` | Entries lost because the buffer was full. Anything above zero needs attention. |
| `filemonk_audit_queue_depth` | Entries waiting to be written |
| `filemonk_audit_log_write_errors_total` | Writes that the database refused |

### WebDAV

| Metric | Labels |
|---|---|
| `filemonk_webdav_requests_total` | `method`, `status` |
| `filemonk_webdav_request_duration_seconds` | `method` |
| `filemonk_webdav_bytes_in_total` / `filemonk_webdav_bytes_out_total` | none |
| `filemonk_webdav_propfind_children_total` | none |

### Database connections

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_db_pool_connections` | `state` (`acquired`, `idle`, `constructing`) | Sum is the current pool size |
| `filemonk_db_pool_max_connections` | none | The configured ceiling. `acquired` reaching it is saturation |
| `filemonk_db_pool_acquires_total` | `result` (`success`, `canceled`, `empty`) | `empty` means a caller waited for a free connection |
| `filemonk_db_pool_acquire_duration_seconds_total` | none | Total time spent waiting for a connection. Rate it against successful acquires for mean wait |

FileMonk does not time single queries. Use `pg_stat_statements` in PostgreSQL for
that.

### Mail

| Metric | Labels | Notes |
|---|---|---|
| `filemonk_mail_queue_depth` | none | Gauge. A depth that does not drain means the relay is refusing or slow |
| `filemonk_mail_deliveries_total` | `kind`, `result` | What the worker saw when it talked to the relay |
| `filemonk_mail_dropped_total` | `kind`, `reason` | Never reached a relay at all. The one to alert on |
| `filemonk_mail_delivery_duration_seconds` | `kind` | Histogram |

An email about [watched folders](../features/uploads.md#watch-a-folder) is tried 5
times over about 3 hours. The `folder_watch_mail` job fails each time. After the
last try, `filemonk_mail_dropped_total` counts it with the reason `attempts_used`.

A delivery that the mail server accepted can still fail later, and FileMonk does not
see that.
