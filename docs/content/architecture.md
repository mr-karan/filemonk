---
title: Architecture
---

# Architecture

How the pieces fit, and why they are the shape they are. Every claim here is
traceable to code in the repository. When a design looks unusual, the reason
is usually a failure mode that shape prevents.

---

## 1. One binary, everything inside it

`filemonk-server` is a single Go process. It serves:

- the JSON API under `/api/v1` (chi router, `cmd/server/main.go`)
- server-rendered pages at `/` (`internal/web`, Go `html/template` plus Alpine.js, no SPA, no frontend dev server)
- WebDAV under `/dav/{slug}`
- TUS resumable uploads under `/api/v1/projects/{slug}/upload`
- background jobs, scheduled in-process

There is no separate worker process, no Redis, no message queue. Jobs are
goroutines driven by `robfig/cron` with a six-field schedule (seconds first),
registered in `internal/jobs/runner.go`. Coordination between instances, if
you run more than one, is a lease column in Postgres, not a broker: a job
row in `background_jobs` carries `lease_owner` and `lease_expires_at`, a run
holds the lease for two minutes and renews it every 30 seconds, and a lapsed
lease can be taken over by another instance with a warning logged and a metric
incremented. Two instances running the same job is exactly what the lease
exists to prevent.

This is a deliberate scale decision. FileMonk is a file server for a named
team, and a queue adds a second stateful component to back up, monitor and
lose data from, in exchange for throughput most instances will never need.

---

## 2. Components

```mermaid
flowchart LR
    B["Browser"] -->|"optional"| P["Reverse proxy"]
    P --> S
    B --> S

    subgraph S["filemonk-server (one binary)"]
        API["JSON API /api/v1"]
        SSR["SSR pages /"]
        DAV["WebDAV /dav/{slug}"]
        TUS["TUS uploads"]
        JOBS["Cron jobs (goroutines)"]
    end

    S --> PG[("PostgreSQL")]
    S --> OS["Object store<br/>S3 / MinIO / R2"]
    S --> LD["Local disk<br/>(optional backend)"]
```

PostgreSQL is the system of record. The object store holds bytes and nothing
else. No metadata an operator needs lives only in a bucket. Local disk is a
first-class backend, not a fallback: it uses the same `Backend` interface,
just with a root directory instead of a bucket.

---

## 3. The request path

### Global middleware, in order

Order matters. Each layer assumes the ones before it.

| # | Middleware | What it contributes |
|---|---|---|
| 1 | `RealIP(trusted_proxies)` | Rewrites `RemoteAddr` from `X-Forwarded-For` only when the peer is a configured proxy. The list is walked from the right, skipping trusted proxies, since the leftmost entry is client-controlled and forging it is a bypass. With no proxies configured, nothing is trusted. |
| 2 | `SecurityHeaders` | Sets security headers for every response. |
| 3 | `RequestBodyLimit` | Caps ordinary request bodies and applies the configured read timeout. |
| 4 | `RequestInfo` | Stashes the client IP and user agent into the request context, for the audit log. It runs after RealIP so it sees the resolved address. One place decides what "the client's address" is. |
| 5 | `CSRF(base_url)` | Compares `Origin` (fallback `Referer`) against `server.base_url` on unsafe methods. Requests with an `Authorization` header are exempt, since a bearer token is not something a browser attaches for a stranger. A wrong `base_url` turns every login into a 403. |
| 6 | `Logging` | Structured request log with trace id, duration, and status. Exports request metrics. Redacts tokens from logged paths. |
| 7 | `Recoverer` (chi) | A panic becomes a 500, not a dead connection. |

### Then the routes

- `/health`, `/health/live`, `/health/ready`: unauthenticated. Readiness
  checks the database and storage.
- `/metrics`: unauthenticated, when `features.enable_metrics` is on.
- `/api/v1/s/*`: public share-link endpoints, no auth (tokens and optional
  passwords are the gate).
- `/api/v1/auth/*`: login, refresh, OIDC callbacks.
- `/api/v1/*` (the rest): `bearerAuth`, a JWT from the `Authorization`
  header, a personal access token, or the session cookie set by the
  server-rendered login. Admin-only subtrees add `RequireAdmin`.
- `/dav/{slug}/*`: HTTP Basic auth where the username is the account email
  and the password is a PAT (`fm_pat_` prefix), then the same project
  context as the API.
- `/`: the SSR frontend, mounted last so it only sees paths nothing above
  claimed. Pages use cookie sessions (`SessionAuth`). Public share pages use
  `OptionalSessionAuth` instead, since a signed-in viewer sees more.

### Project context and RBAC

Inside `/api/v1/projects/{slug}`, `LoadProject` resolves the project and asks
the typed authorization evaluator for `project.read`. Each route then names
the operation it requires, such as `file.download`, `folder.create`,
`member.manage`, or `trash.purge`. File rename, move, and metadata routes are
separate so granting one cannot accidentally grant all three.

Roles and permissions are normalized in `rbac_roles`, `rbac_permissions`, and
`rbac_role_permissions`. `role_id` on membership, team access, and share grant
rows is authoritative. The old enum column remains synchronized during the
compatibility period, but it never decides access. Effective permissions are
the union of every applicable direct and team role. Resource grants join that
union only for the granted file, folder, or descendant.

Built-in project roles (`viewer`, `editor`, `admin`) and share roles (`viewer`,
`uploader`, `editor`) are immutable defaults. Administrators can create custom
project and share roles under Administration -> Roles. Rank orders labels in
the UI only. Authorization never compares role rank. The one explicit bypass
is `user.is_admin`, the instance's root administrator and recovery path.

Share grants and share links use similar names but mean different things:

- A share grant (`share_grants`) gives a specific user or group a normalized
  role on one file or folder. Grant-aware routes under `/api/v1/shared` union
  all matching role permissions, including inherited folder grants.
- A share link (`share_links`) is a public, token-gated URL, optionally
  password-protected, expiring, download-capped, or (for folders) an
  anonymous file drop.

---

## 4. Uploads

`internal/handler/upload.go` implements TUS 1.0.0: `POST` creates a session
(`Upload-Length`, `Upload-Metadata`), `HEAD` reports the offset, `PATCH`
appends a chunk (`application/offset+octet-stream`), `DELETE` cancels.

Every backend is staged the same way, in `internal/handler/upload_staging.go`.
A `PATCH` never writes into the final object. It writes its bytes as one
immutable block under a fresh storage key, registers that block in the
`upload_blocks` table before the write, and marks it committed after the
write succeeds. The acknowledged offset a client sees on the next `HEAD` is
whatever the database says is committed, nothing more. Nothing depends on S3
part boundaries or on local disk on one server, so a resumed upload can land
on a different instance than the one that took the earlier chunks. A short
tail block can be superseded by a longer one that starts at the same offset,
so arbitrary `PATCH` sizes coalesce toward one object per block instead of
one object per tiny write.

Two mechanisms make a concurrent, resumable upload safe:

- An **upload lease** (5-minute TTL) serialises chunk writers on one session.
- A **compare-and-swap on the offset** means a request that lost its lease
  mid-chunk cannot commit a stale result.

A session is complete once `offset_bytes = size_bytes`. There is no status
column to say so separately: it was dropped along with the scratch-file and
S3-multipart pipeline it used to track. Completion instead starts a
background goroutine, still holding the upload lease, that reads the staged
blocks back in order, assembles the final object with one `Put`, verifies
the checksum, and writes the file row. That goroutine is bounded at one hour
and the lease keeps other processes from racing it. The request that
completed the upload waits about ten seconds for the goroutine to finish. If
it has not, the response carries the current offset, and the client polls
`HEAD` instead of holding the connection open. A crash mid-assembly leaves
the session exactly where it was: every staged block is still there, so the
next `HEAD` starts publication again from them. The file row carries the
upload's own id, which makes publication idempotent: a retry that collides
with its own earlier success recognises it instead of overwriting a
published file. Sessions expire after 24 hours. Cleanup rides along on new
uploads at most every five minutes.

The SHA-256 checksum is computed as bytes arrive. Hash state is persisted
per chunk, so a resumed upload resumes the digest, and the final digest is
recorded on the file row. That digest is the reconciler's reference (section 7).

---

## 5. The data model at a glance

| Domain | Tables | Notes |
|---|---|---|
| Accounts | `users`, `personal_access_tokens` | Users include service accounts (no password, PAT-driven). PATs are stored hashed. |
| Projects | `projects`, `project_members` | A project names its storage backend and may carry its own quota. Membership points to normalized project roles. |
| Authorization | `rbac_roles`, `rbac_permissions`, `rbac_permission_scopes`, `rbac_role_permissions` | Typed permission catalogue and reusable project/share roles. |
| Files | `folders`, `files` | Folders form a path tree. Files carry `storage_key`, `checksum_sha256`, `expires_at`, and the current version's `revision_id` and `revision_number`. |
| Versions | `file_revisions` | One row per superseded version of a file, each with its own immutable `storage_key`. See section 9. |
| Teams | `groups`, `team_project_access` | Groups *are* teams: they can own projects (`owner_group_id`), reach additional ones, and supply limits. |
| Sharing | `share_links`, `share_grants` | Public URLs vs directed grants, see above. |
| Deletion | `trash`, `pending_object_deletions` | Deleting moves rows to trash. Purging queues object keys for the reaper (section 7). |
| Auditing | `audit_logs` | Written durably. Labels are captured at write time (section 8). |
| Uploads | `incomplete_uploads`, `upload_blocks`, `upload_receipts` | `incomplete_uploads` is the TUS session: offset, size, lease. `upload_blocks` is the staged bytes behind it, one row per block. `upload_receipts` lets a finished session keep answering `HEAD` and `PATCH` for a week after publication. |
| Jobs | `background_jobs`, `job_runs` | Schedules, lease state, and per-run history. |
| Storage config | `storage_locations`, `storage_credentials` | Backend configuration after first boot (section 6). |
| Policy | `settings` | Singleton row: upload limits, share policy, retention, the admin-UI-editable tier. |

FileMonk is single-tenant: one organisation per install, permanently. Email,
group name and project slug are globally unique, and retrofitting
multi-tenancy later would be expensive. That trade is deliberate
(`docs/design/config-and-ownership.md`).

A file and a folder cannot hold the same name inside the same parent folder.
Database triggers enforce it on every insert or update to `files.name` and
`folders.name`, not just at upload time, so a rename or a move cannot create
the collision either. Files and folders therefore share one namespace per
folder, the way a real filesystem does.

---

## 6. Storage: one interface, two backends, one authoritative table

`storage.Backend` (`internal/storage/storage.go`) is small: `Put`, `Get`,
`Delete`, `GetPresignedURL`, `Exists`, `Copy`. Every backend implements it the
same way, so upload staging (section 4) never needs to know which one it is
talking to. Capabilities beyond that are optional interfaces a caller
discovers by type assertion:

- `RangeReader`: serves part of an object without transferring the rest.
  `RangeSeeker` adapts it into an `io.ReadSeeker` over 8 MiB windows, which
  `http.ServeContent` turns into correct `Range`/`206` handling. This is why
  a WebDAV mount feels like a disk: seeking into a video reads a window, not
  the whole object. (A naive suffix request would bill you 10 GiB to serve
  five bytes.)
- `ExpiringPresigner`: whether presigned URLs genuinely expire. S3's do
  (SigV4 expiry). The local backend builds static paths that never do, so it
  does not implement the interface, and code for whom link lifetime is a
  security property checks `CanExpirePresignedURLs` before redirecting.

There is no interface for multipart uploads. S3 still splits a large `Put`
into parts internally, but that is private to the S3 backend. No caller sees
a multipart capability or branches on it.

The S3 backend validates its bucket with a `HeadBucket` at construction.
That is why a transient object-store outage at boot stops the server, and
why `restart: unless-stopped` self-heals it. It also signs presigned URLs
against `public_endpoint`, not `endpoint`, when configured.

The `storage_locations` table owns backend configuration. On first boot
the `storage` section of the config file seeds it (`SeedFromConfig`,
`internal/service/storageconfig.go`). From then on the database is
authoritative and the file is ignored. The copy an administrator can see and
edit is the one the server follows. A location's identity (type, endpoint,
bucket, root, addressing) freezes once a file or an incomplete upload lives
on it, for two reasons:

- A stored credential is sealed against those exact identity fields. Editing
  them behind its back makes the ciphertext fail to decrypt, instead of
  quietly pointing a credential at a store it was never issued for.
- Repointing a location that holds files would orphan everything in it.
  Moving data between locations is not something the server can do yet.

Credentials can rotate live. The process re-resolves its backends after a
settings change.

At startup, `checkProjectBackends` refuses to run if any project names a
backend that is not registered. The fallback in `GetBackendForProject` would
otherwise quietly store a project's files somewhere other than where the
project says they are. That is not a failure. It just puts data where
nobody will look for it.

---

## 7. Background jobs

All schedules are six-field cron (seconds included), from
`internal/jobs/`. They can be inspected and run manually under
Administration → Jobs.

| Job | Schedule | What it does |
|---|---|---|
| `ttl_reaper` | `0 */15 * * * *` (every 15 min) | Moves files past their TTL **to the trash**, then empties trash entries past `trash_retention_days`, queueing their objects for deletion. Batches of 100. |
| `object_reaper` | `0 */5 * * * *` (every 5 min) | Deletes queued objects whose 2-hour grace has passed, in batches of 500. **The only code in the system that removes bytes from storage.** A failure retries after 15 minutes and keeps the queue row. |
| `token_cleanup` | `0 0 * * * *` (hourly) | Deletes expired refresh tokens. |
| `job_run_cleanup` | `0 0 3 * * *` (daily 03:00) | Prunes job-run history older than 30 days. |
| `storage_reconciler` | `0 */30 * * * *` (every 30 min) | Compares database and object store, see below. |

The 2-hour deletion grace exists for backups: `backup.sh` dumps the database
and then copies objects, so anything deleted between the two steps would be
referenced by the dump and missing from the copy, a file that lists and will
not open. Holding bytes past the grace means a dump can always find what it
references.

The reconciler finds the two ways database and store drift apart, and
reports rather than repairs:

- a row whose object is missing: it lists in the UI and fails on download,
- an object with no row: storage nothing will ever collect,
- an upload session stuck past its grace period with `offset_bytes =
  size_bytes` and no file row: every byte is staged, but publication never
  finished or the client that would have retried it is gone. A session that
  has simply stalled with bytes still missing is a different count, and the
  24-hour session expiry handles it on its own.

It also re-reads a random sample of ten objects per pass (skipping
anything over 64 MiB) and hashes them against the checksum recorded at
upload. Sampling rather than sweeping is a cost decision: verification is
the only part of the job that moves data, and on S3 that is egress. A
mismatch is reported and never repaired. The correct bytes are not available
to the job, and overwriting either side would destroy what a restore needs.
Numbers surface as `filemonk_reconciler_*` metrics. Alert on
`filemonk_reconciler_missing_objects` and `FilemonkChecksumMismatch`.

Deleting a file therefore walks: row → trash (recoverable), purge →
`pending_object_deletions` → grace → `object_reaper` → bytes gone. Watch
`filemonk_pending_object_deletions`: a small steady number is the queue
working. A number that only grows means the reaper cannot reach the store,
and every entry left in the queue is storage being paid for.

---

## 8. The audit pipeline

`internal/service/audit.go`. Handlers call `auditService.Log(ctx, entry)`. The
entry is enriched from the request context (actor label, project label,
client IP from `RequestInfo`, user agent) and pushed onto a **buffered
channel of 10,000** that a single writer goroutine drains to Postgres.

Buffering means an audit write never sits in the request path. The trade is
spelled out: when the buffer is full, the enqueue waits two seconds, and
if the log still cannot be preserved it is dropped loudly:

- an `error`-level log line with the action and running drop count,
- `filemonk_audit_logs_dropped_total` incremented.

Queue depth (`filemonk_audit_queue_depth`) and write errors
(`filemonk_audit_log_write_errors_total`) are exported too. On shutdown the
service drains the buffer before exiting.

!!! note
    Dropping is acceptable for a download event under extreme load and is
    not acceptable for a credential change. That is why credential writes
    go through their own transactional path in
    `StorageConfigService`, with the audit record written in the same
    transaction as the secret.

Audit rows are built to outlive what they name: `actor_label` and
`project_label` are captured at write time, so the record stays readable
after the account or project is deleted.

---

## 9. File version history

A `files` row holds one version: the current one. Replacing a file's content
does not overwrite that row in place. The row's current `storage_key`, size,
checksum, and content timestamp are copied first into a `file_revisions` row
of their own, with its own immutable `storage_key`. Only then does the
`files` row take the new content, and its `revision_number` advances by one.
A version, once written, is never edited. Replacing content again just adds
another `file_revisions` row behind it.

A replacement must name the version it expects to replace
(`expected_revision_id`). If another write already moved the file past that
version, the replacement is refused (`ErrRevisionConflict`) rather than
silently discarding a version neither client saw.

Old versions are not kept forever. `file_version_limit` is an instance
setting (default 10, admin-editable, range 1 to 100) that counts the current
version, so a limit of 10 keeps up to 9 rows in `file_revisions` per file.
Each successful replacement prunes anything past that count, oldest first, in the same
transaction that publishes the new version. A pruned version's row deletion
queues its object for the same 2-hour deletion grace as any other removed
object, and writes an audit log entry for the purge. Deleting a file outright
cascades the same way: every retained version's object is queued for
deletion along with the current one.

Retained versions count toward a project's storage quota. Keeping history
has a real storage cost, and the quota is what makes that cost visible to
whoever is close to their limit rather than a surprise at the invoice.

---

## 10. Where truth lives

The database is authoritative for the namespace. Which files exist,
where they sit in which folder tree, who may reach them, what is trashed,
and what is queued for deletion are all rows. The object store is a byte
store addressed by `storage_key`. Nothing navigates a bucket directly.

Checksums are recorded at upload. Every upload path hashes the bytes it
receives and stores the SHA-256 on the file row. That recorded digest is the
reference the reconciler's sampling verification compares against, the
check that catches a file whose bytes went wrong after the row was written.

This division is what makes the operational claims in
[Deployment](deployment.md) hold: backups that pair a database dump with an
object copy can be verified against each other, restores recover a
consistent namespace, and the reconciler can state precisely when the two
sides disagree.

## Lock order

Anything that places, moves or removes an entry takes the same locks in the
same order: the project's **advisory** lock, then the project row for
**quota**, then **rows**. Folder create, rename, relocate, trash, restore and
purge, file rename, trash, upload publication and content replacement, project
deletion and direct file updates all follow it.

The order is not arbitrary. A file move locks the file row and then, through
the entry-name trigger, the folder it is moving into; trashing a folder locks
the folder and then reaches its files. Run those two at once without a lock
they both take first and each holds what the other wants next, which Postgres
resolves by killing one of them.

`repository.AdvisoryLockFolderMutation` names the domain, and is exported so
nothing carries a second copy of the number.

