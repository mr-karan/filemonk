---
title: Architecture
description: >-
  How FileMonk works inside: one Go process, the request path, uploads, the data
  model, storage, background jobs, the audit log, and lock order.
---

# Architecture

This page explains how FileMonk works inside, for people who change the code or run
it at scale. You do not need it to install or use FileMonk. File names refer to the
[repository](https://github.com/mr-karan/filemonk).

## One binary, everything inside it

`filemonk-server` is a single Go process, wired in `internal/app/app.go`. The
end-to-end test suite calls the same `app.New` constructor, so tests exercise
the production routes and middleware. It serves:

- the JSON API under `/api/v1` (chi router)
- server-rendered pages at `/` (`internal/web`, Go `html/template` plus Alpine.js, no SPA, no frontend dev server)
- WebDAV under `/dav/{slug}`
- the MCP endpoint for AI agents at `/mcp` (`internal/agent`)
- TUS resumable uploads under `/api/v1/projects/{slug}/upload`
- background jobs, scheduled in-process

On shutdown, `cmd/server/main.go` drains HTTP requests first, then
`Application.Close` waits for in-flight upload publications, stops scheduled
and manual background jobs, stops the password-reset worker, drains mail and
audit writers, and closes the database pool.

There is no separate worker process, no Redis, no message queue. Jobs are
goroutines driven by `robfig/cron` with a six-field schedule (seconds first),
registered in `internal/jobs/runner.go`. Coordination between instances, if
you run more than one, is a lease column in Postgres, not a broker: a job
row in `background_jobs` carries `lease_owner` and `lease_expires_at`, a run
holds the lease for two minutes and renews it every 30 seconds, and a lapsed
lease can be taken over by another instance with a warning logged and a metric
incremented. Two instances running the same job is exactly what the lease
exists to prevent.

A queue would add a second component that holds state and needs backups and
monitoring. A file server for one team does not need the throughput it would give.

## Components

<div class="diagram-scroll" tabindex="0" role="region" aria-label="Component diagram">
<svg class="diagram" viewBox="0 0 760 300" role="img" aria-labelledby="arch-title arch-desc" xmlns="http://www.w3.org/2000/svg">
<title id="arch-title">FileMonk components</title>
<desc id="arch-desc">Browsers, scripts, and WebDAV clients reach the filemonk-server process through a reverse proxy. The process contains the web pages, the JSON API, resumable uploads, WebDAV, and background jobs. It talks to PostgreSQL and to one storage backend, S3 or a local directory. Browsers download S3 files straight from the store.</desc>
<defs><marker id="arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="8" markerHeight="8" orient="auto"><path d="M0 0L8 4L0 8z"/></marker></defs>
<g class="box"><rect x="10" y="95" width="130" height="80" rx="6"/><rect x="200" y="105" width="110" height="60" rx="6"/><rect x="370" y="30" width="180" height="210" rx="6"/><rect x="620" y="50" width="130" height="60" rx="6"/><rect x="620" y="160" width="130" height="60" rx="6"/></g>
<g class="line"><path d="M140 135H198"/><path d="M310 135H368"/><path d="M550 80H618"/><path d="M550 190H618"/><path class="dashed" d="M685 220V275H75V177"/></g>
<g class="text"><text x="75" y="125">Browser</text><text x="75" y="143">Script</text><text x="75" y="161">WebDAV client</text><text x="255" y="140">Reverse proxy</text><text class="strong" x="460" y="56">filemonk-server</text><text x="460" y="88">Web pages /</text><text x="460" y="114">JSON API /api/v1</text><text x="460" y="140">Resumable uploads</text><text x="460" y="166">WebDAV /dav/{slug}</text><text x="460" y="192">Background jobs</text><text class="strong" x="685" y="85">PostgreSQL</text><text class="strong" x="685" y="185">Storage</text><text x="685" y="204">S3 or local</text><text x="380" y="268">Downloads from S3, through a two-minute address</text></g>
</svg>
</div>

PostgreSQL is the system of record. The object store holds bytes and nothing
else. No metadata an operator needs lives only in a bucket. Local disk is a
first-class backend, not a fallback: it uses the same `Backend` interface,
just with a root directory instead of a bucket.

## The request path

### Global middleware, in order

Order matters. Each layer assumes the ones before it.

| # | Middleware | What it contributes |
|---|---|---|
| 1 | `RealIP(trusted_proxies)` | Rewrites `RemoteAddr` from `X-Forwarded-For` only when the peer is a configured proxy. The list is walked from the right, skipping trusted proxies, since the leftmost entry is client-controlled and forging it is a bypass. With no proxies configured, nothing is trusted. |
| 2 | `SecurityHeaders` | Sets `X-Content-Type-Options: nosniff`, `Referrer-Policy: strict-origin-when-cross-origin`, `Permissions-Policy`, `Cache-Control: no-store` (overridden for versioned static assets), `X-Frame-Options: DENY`, and `Content-Security-Policy: object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'`. Inline PDF previews (`?preview=1` on `application/pdf` only) switch framing to `X-Frame-Options: SAMEORIGIN` and `frame-ancestors 'self'; sandbox`. |
| 3 | `RequestInfo` | Stashes the client IP and user agent into the request context for the audit log. It runs after `RealIP` so it sees the resolved address. |
| 4 | `CSRF(base_urls)` | Rejects unsafe requests carrying a non-`same-origin` `Sec-Fetch-Site`, or a mismatched `Origin` or `Referer` against the configured base URL the request was sent to. Cookie-authenticated requests (`fm_session` or `fm_refresh`) and `/login` require same-origin evidence (`Origin`, `Referer`, or `Sec-Fetch-Site: same-origin`). Cookieless API clients using bearer tokens outside `/login` do not need origin headers. A wrong `base_url` turns every browser login and write into a 403. |
| 5 | `Logging` | Structured request log with trace id, duration, and status. Exports request metrics. Redacts tokens from logged paths. |
| 6 | `Recoverer` (chi) | A panic becomes a 500, not a dead connection. |

### Then the routes

Ordinary API handlers use `RequestBodyLimit` to cap body size and read time.
Upload routes apply `UploadReadTimeout` and enforce their own size limits.

One `middleware.Authenticator` (`internal/middleware/auth.go`, `session.go`,
and `webdav_auth.go`) handles every credential type across the server:

- `/health`, `/health/live`, `/health/ready`: unauthenticated. Readiness
  checks the database and storage.
- `/metrics`: unauthenticated, when `features.enable_metrics` is on and
  `features.metrics_addr` is empty. With `metrics_addr` set, metrics move to
  that listener.
- `/api/v1/s/*`: public share-link endpoints, no auth (tokens and optional
  passwords are the gate).
- `/api/v1/auth/*`: login, refresh, `POST /api/v1/auth/session` (browser session
  renewal), invite redeem, password reset, and OIDC callbacks.
- `/api/v1/*` (the rest): `Authenticator.Authenticate` reads a JWT from the
  `Authorization` header, a scoped personal access token (`fm_pat_` prefix), or
  the `fm_session` cookie. When `fm_session` expires on a browser API call,
  `Authenticate` marks the `401` with `X-FileMonk-Session: expired`, the client
  calls `POST /api/v1/auth/session` to rotate `fm_refresh`, and retries once.
  Safe `GET` navigations (`Sec-Fetch-Mode: navigate`, such as direct downloads
  or PDF preview frames) renew in place. Read-only PATs are restricted to safe
  HTTP methods, project-scoped PATs are blocked from non-project routes by
  `RequireUnrestrictedPAT`, credential management routes reject all PATs via
  `RequireAccountAuth`, and admin subtrees require both `user.IsAdmin` and (for
  PATs) explicit `admin` scope.
- `/dav/{slug}/*`: `Authenticator.WebDAVAuth` accepts HTTP Basic credentials
  where the username is the account email and the password is a PAT (`fm_pat_`
  prefix), then runs the same `LoadProject` middleware as the API.
- `/mcp`: `Authenticator.AgentAuth` accepts only a PAT or the token of a connected
  app (`fm_oat_` prefix) in the `Authorization` header, never a cookie, and drops instance-administrator rights. The endpoint
  is stateless: each request builds an MCP server with the tools that the token
  may use, so any replica can answer any call. The tools call the same file
  operations, listings, and share service as the API.
- `/mcp/files/{ticket}`: transfers for files that should not pass through a
  model. The ticket is signed with a key derived from `auth.jwt_secret`, expires
  after five minutes, and names the PAT or connected app that asked for it. Each
  use loads it and checks the permissions again.
- `/oauth/*` and `/.well-known/oauth-*`: OAuth 2.1 for apps that connect to `/mcp`,
  when `features.enable_mcp` is on (`internal/oauth`). An app's client ID is the
  HTTPS address of a document that describes it, which FileMonk loads after the
  person signs in, from public addresses only. The person approves at
  `/oauth/authorize`. `POST /oauth/token` exchanges the code, which is bound to a
  PKCE challenge, and rotates refresh tokens. A second use of a code or refresh
  token ends the connection.
- `/`: the SSR frontend, mounted last so it only sees paths nothing above
  claimed. Pages use `Authenticator.SessionAuth`, which reads and rotates
  cookie sessions. Public share pages and `/login` run `SessionAuth` in
  optional mode.

### Project context and RBAC

Inside `/api/v1/projects/{slug}`, `LoadProject` resolves the project and asks
`authorization.Evaluator` for `project.read`. Each route then names the action
it requires through `RequireAction`, backed by one catalogue in
`internal/authorization/actions.tsv` (which generates
`internal/authorization/actions_generated.go`). File rename, move, and
metadata routes are separate so granting one cannot accidentally grant all
three.

Roles and permissions live in `rbac_roles`, `rbac_permissions`, and
`rbac_role_permissions`. The `project_members`, `team_project_access`, and
`share_grants` tables reference roles by `role_id`. The evaluator reads these
assignments through the `user_project_bindings` and `user_grant_bindings` views.
Effective permissions are the union of every applicable direct and team role.
Resource grants join that union only for the granted file, folder, or descendant.

Built-in project roles (`viewer`, `editor`, `admin`) and share roles (`viewer`,
`uploader`, `editor`) are immutable defaults. Administrators can create custom
project and share roles under **Administration > Roles**. Rank orders labels
in the UI only. The evaluator grants instance administrators full project
access. On `/shared` routes the same users follow their share grants.

Share grants and share links use similar names but mean different things:

- A share grant (`share_grants`) gives a specific user or group a normalized
  role on one file or folder. Grant-aware routes under `/api/v1/shared` union
  all matching role permissions, including inherited folder grants.
- A share link (`share_links`) is a public, token-gated URL, optionally
  password-protected, expiring, download-capped, or (for folders) an
  anonymous file drop. The table holds a SHA-256 hash of the token, so a copy
  of the database does not open any link.

### One operations layer and one listing reader

Every file and folder operation has one implementation in `internal/files`
(`files.Operations` and `files.UploadSessions`). REST handlers, `/shared`
handlers, WebDAV, and TUS uploads all call it for create, upload, rename,
move, metadata, trash, restore, purge, replace, copy, read, and download. It
checks permissions before the write and again inside the transaction under one
lock order, and records the audit entry. One error table in
`internal/handler/file_operations.go` maps domain errors to HTTP status codes
for JSON, WebDAV, and TUS.

Project folders, shared folders, and public links share one server-side
listing reader in `internal/listing` (`listing.Read` and `listing.Viewer`).
It loads child folders and files, resolves file kinds and capability flags on
the server, and renders every surface through one shared row partial
(`ui/partials/entry-row.html`).

## Uploads

`internal/handler/upload.go` and `upload_protocol.go` implement the TUS 1.0.0
HTTP surface: `POST` creates a session (`Upload-Length`, `Upload-Metadata`),
`HEAD` reports the offset, `PATCH` appends a chunk
(`application/offset+octet-stream`), and `DELETE` cancels. Session lifecycle
and staging live in `internal/files/upload_sessions.go` and
`internal/files/upload_staging.go`.

Every backend is staged the same way.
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

A session is complete once `offset_bytes = size_bytes`, with no separate status
column. Completion starts a background goroutine, still holding the upload
lease, that reads the staged blocks back in order, assembles the final object
with one `Put`, verifies the checksum, and writes the file row. That goroutine is bounded at one hour
and the lease keeps other processes from racing it. The request that
completed the upload waits up to ten seconds for the goroutine to finish. If
it has not, the response carries the current offset, and the client polls
`HEAD` instead of holding the connection open. A crash mid-assembly leaves
the session exactly where it was: every staged block is still there, so the
next `HEAD` starts publication again from them. The file row carries the
upload's own id, which makes publication idempotent: a retry that collides
with its own earlier success recognises it instead of overwriting a
published file. Sessions expire after 24 hours without progress, and the
`upload_cleanup` background job sweeps expired sessions and completion
receipts every five minutes.

The SHA-256 checksum is computed as bytes arrive. Hash state is persisted
per chunk, so a resumed upload resumes the digest, and the final digest is
recorded on the file row. That digest is the reconciler's reference ([Background jobs](#background-jobs)).

## The data model at a glance

| Domain | Tables | Notes |
|---|---|---|
| Accounts | `users`, `personal_access_tokens`, `oauth_connections`, `oauth_tokens` | Users include `password_version` (incremented on password change or reset to invalidate prior JWTs immediately) and service accounts (no password, PAT-driven). PATs are stored hashed with `read_only`, optional `project_id`, and `admin` scopes. A connection is an app that a person approved. Its codes, access tokens, and refresh tokens are stored hashed. |
| Projects | `projects`, `project_members` | A project names its storage backend and may carry its own quota. Membership points to normalized project roles. |
| Authorization | `rbac_roles`, `rbac_permissions`, `rbac_permission_scopes`, `rbac_role_permissions` | Typed permission catalogue and reusable project/share roles, queried through `user_project_bindings` and `user_grant_bindings`. |
| Files | `folders`, `files` | Folders form a path tree (`path_within()`). Files carry `storage_key`, `checksum_sha256`, `content_created_at`, `expires_at`, and the current version's `revision_id` and `revision_number`. |
| Versions | `file_revisions` | One row per superseded version of a file, each with its own immutable `storage_key`. See [File version history](#file-version-history). |
| Teams | `groups`, `team_project_access` | Groups *are* teams: they can own projects (`owner_group_id`), reach additional ones, and supply limits. |
| Sharing | `share_links`, `share_grants` | Public URLs vs directed grants, see above. |
| Deletion | `trash`, `pending_object_deletions` | Deleting moves rows to trash. Purging queues object keys for the reaper ([Background jobs](#background-jobs)). |
| Auditing | `audit_logs` | Written durably. Labels are captured at write time ([The audit pipeline](#the-audit-pipeline)). |
| Uploads | `incomplete_uploads`, `upload_blocks`, `upload_receipts` | `incomplete_uploads` is the TUS session: offset, size, lease. `upload_blocks` is the staged bytes behind it, one row per block. `upload_receipts` lets a finished session keep answering `HEAD` and `PATCH` for a week after publication. |
| Jobs | `background_jobs`, `job_runs`, `reconciliation_cursors` | Schedules, lease state, per-run history, and saved reconciler scan positions and findings. |
| Folder watches | `folder_watches` | Who gets an email about new files in which folder, and up to which moment they have seen them. |
| Storage config | `storage_locations`, `storage_credentials` | One active location per backend type after first boot ([Storage: one interface, two backends, one authoritative table](#storage-one-interface-two-backends-one-authoritative-table)). |
| Policy | `settings` | Singleton row: upload limits, share policy, retention, the admin-UI-editable tier. |

FileMonk is single-tenant: one organisation per install, permanently. Email,
group name, and project slug are globally unique, and retrofitting
multi-tenancy later would be expensive. That trade is deliberate.

A file and a folder cannot hold the same name inside the same parent folder.
Database triggers enforce it on every insert or update to `files.name` and
`folders.name`, not just at upload time, so a rename or a move cannot create
the collision either. Files and folders therefore share one namespace per
folder, the way a real filesystem does.

## Storage: one interface, two backends, one authoritative table

`storage.Backend` in `internal/storage/storage.go` defines object reads,
writes, copies, deletes, and presigned URLs. Both local and S3 storage
implement it.

`RangeReader` is optional. `RangeSeeker` reads objects in 8 MiB windows so
`http.ServeContent` can serve range requests without reading the rest of the
object. WebDAV uses this when a client seeks within a file. Other full
downloads that FileMonk serves from S3 use one request for the whole object.

`Backend.PresignedURLsExpire` reports whether a presigned URL genuinely
expires. S3 signs its expiry with SigV4 (two minutes for downloads, set in
`internal/files/download.go`). The local backend does not support presigned
URLs (`PresignedURLsExpire` returns `false` and `GetPresignedURL` returns an
error), so local downloads always stream through FileMonk. Download code
checks `CanExpirePresignedURLs` before redirecting.

S3 splits large `Put` calls into parts internally.

The S3 backend validates its bucket with a `HeadBucket` at construction.
That is why a transient object-store outage at boot stops the server, and
why `restart: unless-stopped` self-heals it. It also signs presigned URLs
against `public_endpoint`, not `endpoint`, when configured.

The `storage_locations` table owns backend configuration, with at most one
active location per backend type (`local` and `s3`). On first boot
the `storage` section of the config file seeds it through `seedFromConfig` in
`internal/service/storageconfig.go`. From then on the database is
authoritative and the file is ignored. The copy an administrator can see and
edit is the one the server follows. Creating a location for a backend type
that has none registers it immediately without a restart. A location's
identity (type, endpoint, bucket, root, addressing) freezes once a file or an
incomplete upload lives on it, for two reasons:

- A stored credential is sealed against those exact identity fields. Editing
  them behind its back makes the ciphertext fail to decrypt, instead of
  quietly pointing a credential at a store it was never issued for.
- Repointing a location that holds files would orphan everything in it.
  Moving data between locations is not something the server can do yet.

Credentials can rotate live. The process re-resolves its backends after a
settings change, and a background refresher (`StartRuntimeConfigRefresh`)
reloads `settings` and `storage_locations` every five seconds across replicas
(while SMTP reloads on its next use after the same five-second TTL). Rate
limiters remain in-process per replica; deployments needing a cluster-wide
ceiling enforce it at a shared proxy.

At startup, `checkProjectBackends` refuses to run if any project names an
unregistered backend. `GetBackendForProject` only returns the backend named
by the project.

## Background jobs

All schedules are six-field cron (seconds included), from
`internal/jobs/`. They can be inspected and run manually under
Administration → Jobs.

| Job | Schedule | What it does |
|---|---|---|
| `upload_cleanup` | `0 */5 * * * *` (every 5 min) | Removes expired TUS upload sessions and expired completion receipts. |
| `ttl_reaper` | `0 */15 * * * *` (every 15 min) | Moves files past their TTL **to the trash**, then empties trash entries past `trash_retention_days`, queueing their objects for deletion. Batches of 100 within a one-minute pass budget, draining past failing entries. |
| `object_reaper` | `0 */5 * * * *` (every 5 min) | Deletes queued objects whose 2-hour grace (`object_deletion_grace()`) has passed, in batches of 500 within a one-minute pass budget. **The only code in the system that removes bytes from storage.** A failure retries after 15 minutes and keeps the queue row, while the pass continues draining later entries. |
| `token_cleanup` | `0 0 * * * *` (hourly) | Deletes refresh tokens in batches of 1,000: every token of a sign-in that has fully expired, and any token more than 7 days past its expiry. Also deletes expired codes and tokens of connected apps, and connections that have ended. |
| `job_run_cleanup` | `0 0 3 * * *` (daily 03:00) | Prunes job-run history older than 30 days. |
| `file_ttl_backfill` | On request | Applies the maximum lifetime to existing files, after an administrator selects **Apply to existing files**. |
| `file_drop_mail` | `0 */1 * * * *` (every minute) | Emails people when files arrive in their file drop. Like the next two jobs, it records the notice before it sends, so a crash in between can lose an email but not repeat one. |
| `token_expiry_mail` | `0 */5 * * * *` (every 5 min) | Warns people whose access token expires within 7 days. |
| `storage_warning_mail` | `0 */10 * * * *` (every 10 min) | Warns project administrators when storage is 90% full. |
| `folder_watch_mail` | `0 */1 * * * *` (every minute) | Emails people about new files in folders they watch. It finds them in `files` by `content_created_at` and checks access just before it sends. It sends first and records after, so a crash in between can repeat an email but not lose one. |
| `webhook_delivery` | `0 */1 * * * *` (every minute) | Sends file and folder changes to webhooks. Registered only while `webhooks.enabled` is on. |
| `webhook_cleanup` | `0 0 3 * * *` (daily 03:00) | Removes webhook history older than 30 days. |
| `storage_reconciler` | `0 */30 * * * *` (every 30 min) | Compares database and object store, see below. |

The 2-hour deletion grace (defined once in the `object_deletion_grace()` SQL
function and managed through `repository.ObjectDeletionRepository`) exists for
backups: `backup.sh` dumps the database and then copies objects, so anything
deleted between the two steps would be referenced by the dump and missing from
the copy, a file that lists and will not open. Holding bytes past the grace
means a dump can always find what it references. Direct upload paths (shared
folders, drop links, WebDAV `PUT` and `COPY`) also register new object keys in
`pending_object_deletions` before writing bytes, then claim the key inside the
publication transaction; a crash or rollback leaves cleanup to the reaper.

The reconciler walks live files and retained versions using saved cursors in
`reconciliation_cursors` ordered by `(content_created_at, id)`, skipping
content written in the last 15 minutes so replaced content gets the same grace
period as new files. Findings accumulate across batches and persist on the
metrics until a clean full pass completes. It reports rather than repairs:

- **Missing objects**: 500 entries per pass checked with `Exists`. A row whose
  object is missing lists in the UI and fails on download.
- **Stalled uploads**: sessions with no progress for 24 hours, plus an error
  count for sessions stuck past 15 minutes with `offset_bytes = size_bytes`
  and no file row.
- **Checksum verification**: 10 entries per pass (skipping anything over
  64 MiB) re-read and hashed against the SHA-256 recorded at upload. Walking
  in small batches bounds S3 egress per pass while covering every eligible file
  across passes. After a full pass that read every object, scheduled runs skip
  this scan for 7 days and report the saved findings. A manual run always
  scans. A mismatch is reported and never repaired. The correct bytes
  are not available to the job, and overwriting either side would destroy what
  a restore needs.
- **Unknown objects**: lists every object in one run and reports those that no
  file, version, upload session, staged block, or queued deletion refers to.
  Every write registers its key first, so an upload in progress is known. Once
  the listing succeeds, scheduled runs skip this scan for 7 days as well.

Numbers surface as `filemonk_reconciler_*` metrics. Alert on
`filemonk_reconciler_missing_objects` and `FilemonkChecksumMismatch`.

Deleting a file therefore walks: row → trash (recoverable), purge →
`pending_object_deletions` → grace → `object_reaper` → bytes gone. Watch
`filemonk_pending_object_deletions`: a small steady number is the queue
working. A number that only grows means the reaper cannot reach the store,
and every entry left in the queue is storage being paid for.

## The audit pipeline

An audited change writes its event in the same transaction (`AuditEvent` in
`internal/repository/audit.go`). This covers files, folders, uploads, and the trash;
projects, members, teams, roles, share links, and grants; and users, passwords,
tokens, service accounts, SSO identities, and settings. If the change rolls back,
there is no event. If the event cannot be written, the change fails and nothing has
changed, with one exception: a failed user deletion may already have removed that
person's name from entries in the trash.

Events that record no change go through a queue: downloads, use of share links,
sign-ins, refused sign-ins, sign-outs, password reset requests, and test emails.
Signing out, and signing in without a change to the account, must work even if the
audit log cannot be written. Handlers pass `model.RequestFacts` and the audit
entry to `AuditService.Log` in `internal/service/audit.go`. The request facts carry
the client IP and user agent. A single writer drains the buffered channel of
10,000 entries to PostgreSQL. A crash loses the entries that are still queued.

When the channel fills, enqueue waits up to 100 ms. A dropped entry
increments `filemonk_audit_logs_dropped_total` and writes an `ERROR` line with the
action and the number of entries dropped so far.

Queue depth (`filemonk_audit_queue_depth`) and write errors
(`filemonk_audit_log_write_errors_total`) are exported too. On shutdown the
service drains the buffer before exiting.

!!! note
    Dropping is acceptable for a download event under extreme load and is
    not acceptable for a credential change. That is why a change never uses
    the queue.

Audit rows are built to outlive what they name: `actor_label` and
`project_label` are captured at write time, so the record stays readable
after the account or project is deleted.

## File version history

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

## Where truth lives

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

`repository.TreeStore` owns files, folders, revisions, and trash under one
transaction helper (`mutateProject` in `internal/repository/project_mutation.go`).
Anything that places, moves, or removes an entry takes the same locks in the
same order: the project's **advisory** lock (`LockProjectMutation`), then the
project row for **quota** when the write changes stored bytes, then **entry
rows**. Folder create, rename, relocate, trash, restore and purge, file
rename, move, metadata, trash, upload publication and content replacement,
project deletion, and WebDAV transfers all follow it.

The order is not arbitrary. A file move locks the file row and then, through
the entry-name trigger, the folder it is moving into; trashing a folder locks
the folder and then reaches its files. Run those two at once without a lock
they both take first and each holds what the other wants next, which Postgres
resolves by killing one of them.

`TreeStore` owns this lock order inside its repository transactions.
`files.Operations` passes in-transaction authorization checks (`FileMutationCheck`
and `FolderMutationCheck`) that run after the locks are held.

