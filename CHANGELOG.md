# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
FileMonk uses [semantic versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Added

- **Account settings and self-service password changes.** Added the `/account`
  page and `PUT /api/v1/users/me/password`. Changing a local password verifies
  the current password, ends all other sessions and outstanding invite or reset
  links in one transaction, increments `password_version` to invalidate prior
  access tokens immediately, and keeps the active browser signed in.
- **Scoped personal access tokens.** Tokens created under `/tokens` or
  `POST /api/v1/tokens` now support `read_only` (default `true`), optional
  single-project binding (`project_slug`), and explicit instance-admin scope
  (`admin`, default `false`, cannot combine with `project_slug`). Migration
  `000039` keeps existing tokens read-write across their owner's roles and
  share grants while requiring a new token with explicit `admin` scope for
  instance administration.
- **Browser Move, folder uploads, and ZIP downloads.** Added single-item and
  bulk **Move** dialogs, folder uploads through the **Upload folder** picker
  and drag-and-drop directory traversal, and streaming folder or multi-select
  ZIP downloads (`GET /api/v1/projects/{slug}/download-zip` and
  `GET /api/v1/shared/download-zip`, capped at 200 selected items).
- **Project audit log page.** Added `/p/{slug}/audit`, linked from the project
  toolbar for members with `audit.read`.
- **Single-request multipart project uploads.** Added
  `POST /api/v1/projects/{slug}/files` supporting `folder_id`, `file`, and
  `conflict_policy` (`error`, `skip`, `keep_both`, `replace`) through the same
  upload path used by shared folders.
- **OpenAPI 3.1 contract.** Checked `openapi.yaml` into the repository and
  added an end-to-end test that verifies registered API routes against the
  spec in CI.
- **Standalone migration command.** Added the `-migrate` flag to
  `filemonk-server` to load only database configuration, run embedded
  migrations, log the schema version, and exit.
- **Release pipeline and standalone Compose deployment.** Added a tag-triggered
  release workflow that publishes multi-arch (`linux/amd64`, `linux/arm64`)
  images to `ghcr.io/mr-karan/filemonk`, GoReleaser archives and checksums for
  Linux and macOS, and a no-clone `deploy/docker-compose.yml`.
- **Local storage metrics.** Instrumented `LocalBackend` to emit
  `filemonk_storage_operation_duration_seconds`,
  `filemonk_storage_operation_errors_total`, and
  `filemonk_storage_bytes_transferred_total` with `backend="local"`.
- **Incremental backups for S3 and local storage.** Updated `scripts/backup.sh`
  to sync S3 into a persistent `s3-mirror/` directory, write hard-linked
  `snapshots/` containing `filemonk.dump`, `objects/`, `local/`, and
  `manifest.txt`, and update a `latest` symlink. Updated
  `scripts/restore-drill.sh` to cover both backends and verify inode reuse.

### Changed

- **Environment-only startup and strict variable validation.** Omitting
  `-config` starts FileMonk from environment variables and defaults alone.
  Unrecognized `FILEMONK_*` environment variables now stop startup with an
  error instead of being ignored.
- **Multi-replica runtime config refresh.** Settings and storage locations
  refresh from PostgreSQL every five seconds across replicas, and SMTP
  configuration refreshes on next use after the same five-second TTL.
- **Version history and file actions UI.** Formatted file sizes and relative
  timestamps on the version history page, added progress tracking for
  replacement uploads, and renamed the row action label from **Share link** to
  **Share**.
- **Removed unused instance RBAC permission rows.** Dropped unused `instance.*`
  rows from `internal/authorization/actions.tsv` and migration `000039`.
  Instance administration continues to use `user.is_admin`.
- **Development Compose and CI.** Shared one built server image across
  `migrate`, `seed`, `seed-outsider`, and `api` in `docker-compose.yml`. Added
  PostgreSQL-backed Go race testing across stateful packages and `govulncheck`
  to CI.

### Fixed

- **Browser session renewal for API requests and uploads.** Added
  `POST /api/v1/auth/session` and in-place renewal for safe navigations so
  expired 15-minute `fm_session` cookies rotate from `fm_refresh` without
  aborting long TUS uploads or signing out idle browser tabs.
- **Sandboxed inline PDF previews.** Requests with `?preview=1` for files with
  stored MIME type `application/pdf` now stream through FileMonk with
  `Content-Disposition: inline`, `X-Frame-Options: SAMEORIGIN`, and a
  sandboxed `Content-Security-Policy` on both S3 and local backends. All other
  file types keep `Content-Disposition: attachment` and `frame-ancestors 'none'`.
- **Valid XML namespaces in WebDAV `PROPFIND` responses.** Added an XML header
  and declared `xmlns:FM="urn:filemonk"` on `D:multistatus` so strict WebDAV
  parsers accept responses.
- **Streaming downloads for password-protected public shares.**
  `POST /api/v1/s/{token}/verify` now sets a 15-minute signed `HttpOnly`
  `SameSite=Lax` `fm_share_unlock` cookie scoped to `/api/v1/s/{token}`, so
  browsers stream downloads straight to disk instead of buffering files in
  memory.
- **Narrow-viewport token controls.** Kept personal access token actions
  visible on narrow screens.

### Security

- **Hardened CSRF checks.** Unsafe cookie-authenticated requests and `/login`
  now require same-origin evidence (`Origin`, `Referer`, or
  `Sec-Fetch-Site: same-origin`), rejecting cookie requests that omit both
  `Origin` and `Referer` without `Sec-Fetch-Site: same-origin`.
- **Baseline Content-Security-Policy headers.** Added
  `Content-Security-Policy: object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'`
  to every response, relaxing framing only for sandboxed same-origin PDF
  previews.
- **Credential management restricted to interactive sign-ins.** Blocked
  personal access tokens from changing passwords or managing tokens.

## v0.2.0 - 2026-11-28

### Upgrading

Read this before deploying 0.2.0 over 0.1.x.

- **The `filemonk` CLI is gone.** It called API routes the server never had, so
  it could not work against a real instance. Use the REST API or WebDAV.
- **Five configuration keys are ignored**: `auth.pat_prefix`,
  `database.migrations_dir`, `server.write_timeout`, `storage.local.base_url`
  and `storage.s3.presign_expiry`. None of them changed behavior before either.
  The server still starts if they are set.
- **WebDAV audit actions use the REST names.** A WebDAV upload is logged as
  `file.upload`, a move as `file.move`, and so on, with `metadata.via` set to
  `webdav`. Rows written before the upgrade keep their `webdav.*` names, so
  update any alert or saved search that matched them.
- **Some status codes changed.** A refused read of a shared resource returns
  404 on the API, as the pages already did. Changing or deleting a project's
  root folder returns 403 on every route. Moving a folder into its own subtree,
  and uploading to a shared folder that disappears mid-upload, return 409.
  WebDAV `MKCOL` on the project root returns 405, and a `Destination` header on
  another origin returns 502.
- **Instance administrators follow their grant on `/shared` routes.** Project
  routes keep the administrator bypass.
- **Rolling back past migration `000038` downgrades custom roles.** The down
  migration restores the old role column and fills it with `viewer` for every
  member, grant and team holding a custom role, which is all the 0.1.x binary
  can read. Take a dump before deploying.

### Added

**A per-address limit on password reset requests.** Each client address gets
`rate_limit.password_reset_requests` requests per
`rate_limit.password_reset_request_window` (10 per five minutes by default),
on top of the existing cooldown per email address. One worker sends reset
mail from a bounded queue and stops cleanly at shutdown. A throttled request still gets
the same 202 as any other, so the response says nothing about accounts.

**The last active instance administrator is protected.** Demoting or deleting
them returns 409, including when two demotions race.

**Long lists page instead of stopping.** Projects, shared items and groups used
to cut off at 100 or 200 entries. Every list now pages.

**Structured previews and ZIP browsing.** CSV and TSV open as sortable tables
with a header toggle and a source view, and cope with quoted fields and uneven
rows. Markdown renders with raw HTML disabled and no automatic image requests.
JSON previews keep large numbers, the original numeric notation, and duplicate
keys. ZIP archives list their members and serve one at a time without
extracting to disk. A member is verified before the download is admitted and
then streamed, so a 32 MiB member costs a handful of range requests and the
decompressor's working set rather than an in-memory copy. Processing limits,
cancellation, and archive validation bound all of it.

**Upload recovery that survives a server restart.** Acknowledged progress lives
in immutable, backend-stored staging blocks, so a PATCH of any size is accepted
and nothing depends on S3 part boundaries or a scratch file on one server. The
final object is assembled in the background once the last byte lands. A
request waits up to ten seconds for it and otherwise returns the offset, and
the client polls `HEAD` until `X-File-Id` appears. Completion receipts answer
`HEAD` for seven days, so a lost final response never costs another upload.
The browser recovers an upload across a reload, verifies a reselected file
byte for byte before resuming, supports pause and cancel, and refuses to run
one transfer from two tabs at once.

**Upload conflict policies.** `skip`, `keep_both`, and `replace` join the
default `error`, as a batch default with per-file overrides. Keep-both numbers
the name before the extension, keeping `.tar.*` compounds whole, and the same
rule names a trash restore that collides with a live entry. Outcomes carry
stable conflict codes and the final filename, and are visible in the upload
queue. Anonymous drops still reject conflicts.

**Server-side search filters.** MIME type, uploader, modified date, size, and
file-or-folder filters apply alongside the name search and before pagination,
over one shared result set with deterministic ordering, bookmarkable URLs, and
previous/next navigation. Filters can be cleared one at a time or all at once,
empty results explain themselves, and every query has a bound and a deadline.
Trashed and expired files are excluded.

**File version history.** Replacing a file, whether by upload, by restore, or
by WebDAV `PUT`, `COPY`, or `MOVE`, keeps the previous content as an immutable
version under the same file ID. The version history page lists uploader,
timestamp, size, and checksum with download and restore for each. Restore
creates a fresh object and a new current version. A stale replacement is
rejected against the expected revision. **Versions per file** is an instance
setting defaulting to 10, including the current one, and retained versions of
live files count toward quota. Pruning, trash recovery, final purge, the
deletion grace, auditing, and integrity reconciliation all cover versions.
Existing share links follow the current version without exposing history.

**`GET /projects/{slug}/search/uploaders`** lists the people with live files in
a project, for the search filter's uploader picker.

### Changed

**One implementation of every file and folder operation.** REST, `/shared`,
WebDAV and resumable uploads now call the same code for create, upload, rename,
move, metadata, trash, restore, purge, replace, copy, read and download. That
code checks permission before the write and again inside the transaction that
makes it, under one lock order, and writes the audit entry. One table maps each
error to its HTTP status for JSON, WebDAV and TUS.

**One access decision.** Pages, the API and WebDAV ask the same evaluator,
backed by one catalogue of actions. Bearer tokens, personal access tokens,
WebDAV basic credentials and browser sessions go through one authenticator.

**The server and the test suite are built by the same code**, so tests run the
production routes and middleware.

**One folder page.** Project folders, shared folders and public links use one
row partial and one folder listing built on the server, which also renders the
file kind, size and date. Public share pages show dates as "27 Nov 2026"
instead of in the browser's locale. Settings, role options and share policies
render on first paint.

**Background jobs.** The reconciler's indexed scans go from about 170 ms and
250 ms to under 3 ms at 120,000 files. Its findings persist until a clean full
pass instead of resetting with each batch, and replaced content gets the same
grace period as new files. The trash and object reapers drain past entries
that keep failing instead of stalling on them. A one-minute pass ends cleanly
rather than as a failed run. Shutdown waits for jobs started by hand.

**A 20 MiB resumable upload allocates about 11 MB instead of 42 MB.** The
staging and assembly loops reuse one block buffer.

**Comments and tests.** Comments that only restated the code are gone. Tests
that could not fail, or that checked the implementation against itself, were
removed or rewritten to check what a client sees.

**Files and folders share one namespace inside a folder on every write path.**
Upload, rename, move, folder creation, and trash restore all refuse a name the
other kind of entry holds, enforced by a trigger on each table. The triggers
lock the parent folder row and never the project, so they cannot deadlock with
the upload quota transaction.

**Quota accounting.** The usage query is two covering-index sums, files plus
retained versions, instead of a per-row subquery, and each publication takes
the project lock once. A replacement is charged its full new size at session
creation as well as at publication.

**WebDAV overwrites** longer than the object grace period extend their cleanup
deadline as bytes stream in, instead of being reaped and rejected at the end.

**The upload conflict control defaults to Replace existing** for members who
may delete files, because a replacement keeps the previous version. Members
without that permission keep Keep both. The control was a stacked form field
that stood a row taller than the buttons beside it, and is now one inline
control at button height.

**Development compose stack and CI.** The development Docker Compose stack and
CI now use SeaweedFS (`seaweedfs`, S3 API on `localhost:9000`) and
`amazon/aws-cli` (`s3-init`) instead of MinIO and `mc`, because MinIO's Docker
Hub images are no longer published. `just dev` starts SeaweedFS and `s3-init`
alongside the database, and `scripts/backup.sh` and `scripts/restore-drill.sh`
use the AWS CLI. Existing local MinIO volumes are not migrated. Run
`docker compose down -v` to start fresh.

**Documentation.** Every page was rewritten for plainer English and checked
against the code. `docs/deploying.md` moved to `docs/content/deployment.md`, so
it lives in the documentation tree with every other page. Links from the README
changed with it.

### Removed

**The `filemonk` command-line client** and its build target. See Upgrading.

**The legacy `role` column** on project members and share grants, and the
trigger that kept it in sync. Role IDs and the binding views replace it.

**The scratch-file and S3 multipart upload pipeline.** Every session is staged.
Sessions from the earlier pipeline end at the staging migration and are
uploaded again. Open S3 multipart uploads they leave behind fall to the
bucket's lifecycle rule.

### Fixed

- Drop links no longer put the names, sizes and checksums of earlier
  submissions in the page source, and return 404 while drop links are
  disabled. Turning drop links or public links off now also stops uploads
  already in progress.
- A folder zip from a share link returns an error when its first file cannot
  be read, instead of a 200 with an empty archive. A link revoked or expired
  mid-request no longer serves the download. Links to trashed folders can be
  revoked. An empty project root downloads as `folder.zip`.
- A file moved into a folder that is being trashed at the same moment is no
  longer left live inside the trashed folder. Renames and metadata edits no
  longer undo a concurrent move, rename or expiry change.
- WebDAV `MOVE` checks the rename permission when the name changes, validates
  the destination before trashing what it replaces, and rechecks permission
  inside the transaction. `MOVE` and `COPY` refuse a `Destination` on another
  origin.
- Restoring a folder next to a live file of the same name renames it instead of
  failing with 500. Restored files whose expiry passed in the trash come back
  without it. Restore and trash timestamps are taken after the project lock
  wait. Renaming a folder no longer rewrites the paths of an unrelated trashed
  folder that once had the same path.
- A resumable upload that replaces a file rechecks the uploader's permission
  inside the publication transaction. Replacing a file near its quota is no
  longer refused when pruning old versions makes room. Uploads over a team
  quota are refused at creation. TUS uploads and password reset requests
  record the client address and user agent in the audit log.
- Uploads through shared folders, drop links, WebDAV `PUT` and `COPY` queue
  their object for cleanup before writing it, so a crash or failed rollback no
  longer leaves an object in storage with no row pointing at it.
- Expired upload sessions are swept every five minutes instead of only when a
  new upload starts. A database error while authorizing a replacement returns
  500 instead of 403.
- An S3 download whose presigned URL fails is streamed instead of failing with
  500.
- A shared-folder refresh no longer fails because the browser tab that started
  it closed. Expired browser tokens no longer trigger a personal access token
  lookup. A brief database error during session renewal no longer signs the
  user out, and one during personal access token sign-in returns 500 instead of
  401.
- Creating a storage location registers it at once instead of after a restart.
  A relative local storage root is stored as an absolute path. Rotating the
  settings encryption key re-encrypts the SMTP password too, so mail keeps
  working once the previous key is removed. A rejected SMTP `QUIT` no longer
  leaks the connection.
- The local backend rejects a non-empty stream declared as zero bytes.
- WebDAV listings percent-encode names in `href`, so names with `#`, `?`, `%`
  or spaces work in Finder and rclone, and mark folders with the `DAV:`
  collection element.
- User and group search treat `%` and `_` literally.
- Project deletion is audited only once it succeeds. Audit rows from shared
  folders and public links carry the project name.
- Team member search in the group and team pickers works again. Sorting the
  access token table works. Replace works while searching. The admin project
  list keeps its fullest-first order, and a failing job's error stays under
  its job. A team page no longer fails with 500 once the team is attached to a
  project. The paused upload controls fit the queue row on narrow screens.
- The file expiry dialog says expired files move to the trash, which is what
  happens.

- Public preview downloads stay on the authorized same-origin endpoint.
- `HEAD` on a completed upload while it is being published reports the offset
  instead of a conflict, so a client recovering from a lost final response no
  longer counts the upload as failed.
- The browser's recovery budget resets after every successful chunk.
- Fresh uploads start sending immediately. The recovery fingerprint is computed
  alongside rather than before the first byte.
- A search scoped to a folder no longer returns that folder itself.
- The uploader picker no longer runs a project-wide scan on every folder view.
- README claims about storage selection corrected.

### Schema

Migrations `000036_reconciliation_content`, `000037_tree_paths` and
`000038_project_definitions`. `000036` re-keys the reconciler on content age
and restarts its cursors. `000037` adds `path_within()` for folder
containment. `000038` drops the legacy `role` columns and their sync trigger,
adds the `user_project_bindings` and `user_grant_bindings` views, and moves
the storage-used, project-limit and deletion-grace definitions into SQL
functions shared by quota enforcement and display.

Migrations `000030_upload_staging` to `000033_file_revisions`. `000030` drops
`upload_parts` and the `multipart_upload_id`, `part_size`, `status`, and
`cleanup_claimed_at` columns of `incomplete_uploads`, and deletes any session
in that table. Indexes are added on `files(storage_key)`,
`file_revisions(created_at, id)`, and `file_revisions(project_id)`.

Rolling an image back past `000030` is not a plain version change. The previous
binary writes columns that migration drops, so the database has to come down
with it, and `000033` refuses to migrate down while any version history exists.
Take a dump before deploying. [Deployment](docs/content/deployment.md) lists
both cases with the rest of the rollbacks that lose data.

## v0.1.0 - 2026-09-03

First public release.

FileMonk ran in private use before this tag, but nothing was published. There
is no upgrade path to describe and no earlier version to have had bugs, so this
entry says what the release contains rather than how it got here. Expect
breaking changes before 1.0, including in the database schema.

### Added

**One binary and PostgreSQL.** The same process serves the REST API, WebDAV,
and the web interface. The pages are server-rendered Go templates with
Alpine.js for behaviour, not a separate single-page app with its own build and
dev server. Configuration is one HUML file plus environment variables.

**Storage per project, local filesystem or S3-compatible.** Tested against AWS
S3, MinIO, Cloudflare R2, and Backblaze B2. Downloads go out as presigned URLs
so the bytes do not pass through the application. Storage locations seed from
the config file on first boot and are managed from the admin UI afterwards.

**Resumable uploads over [TUS](https://tus.io).** An interrupted transfer
resumes from the last received byte and carries its SHA-256 state across the
resume, so a drop at 9 GB of a 10 GB file costs one gigabyte. Large files use
S3 multipart natively. A separate simple endpoint handles small files.

**Two sharing mechanisms, kept distinct.** A share link is a public URL behind
a 24-byte token, with an optional bcrypt-hashed password, an expiry date, and a
download limit. A share grant gives a named user or team viewer or editor
access with no public URL, on a single file or as a cascading folder grant.
Both are revocable, and revocation takes effect immediately.

**Project roles and teams.** Every project has members with roles. The owner is
always an admin and a system administrator can enter any project. Teams carry
their own storage quota, file-size ceiling, and retention default. Where a
user's team limits and the project's limits disagree, the more restrictive one
applies.

**Deletion in stages.** A TTL set per file, per folder, or inherited from a
team moves a file to the trash when it expires. The trash keeps it restorable
for a retention window, and saving over a file through WebDAV puts the previous
version there too. Purged bytes are removed only after a grace period, so a
database dump and an object copy taken hours apart still describe the same
state. Backups depend on that property.

**Continuous checksum verification.** SHA-256 is recorded at upload. A
background job re-reads and rehashes a sample of objects on a schedule. A
mismatch is reported, never silently repaired, because neither copy is known to
be the correct one.

**Audit log per project.** Uploads, downloads, renames, moves, deletes, share
creation, share revocation, share access, and member changes each record the
user, IP address, and user agent, and are queryable by the project's
administrators. Project and actor labels are resolved when the row is written,
so a record stays readable after the project or user is deleted. Users see a
lighter activity stream covering the files they can already read.

**Accounts without passwords over chat.** An administrator creates the account
and issues a single-use invitation link that expires in seven days. The
recipient sets their own password. The token travels in the URL fragment, so it
never reaches a request line, an access log, or a `Referer` header, and the
page clears it from the address bar with `history.replaceState`. Password reset
works the same way when a mail relay is configured, with 45-minute links.
Requests answer with the same body and the same timing for every address, so
the endpoint does not reveal which addresses have accounts.

**OIDC sign-in**, alongside password authentication.

**Optional SMTP**, configured from the admin UI with a synchronous test-message
step so a misconfiguration surfaces while you are looking at it. The relay
password is sealed by the same host-bound keyring that protects storage
credentials, and bound to the host, port, username, and sender it was entered
for. No endpoint returns it and no audit entry records it. Mail is never a
dependency: an invitation is a copyable link whether or not it can also be
delivered.

**An email domain allowlist**, enforced in one place that every
account-creating path goes through, including admin creation, OIDC first
sign-in, and service accounts. Empty means no restriction. Service accounts are
constrained rather than exempted, so an administrator cannot give one a
colleague's address.

**Rate limiting on the anonymous auth endpoints**, shared between the JSON API
and the HTML form so using both doors does not double the allowance. Login
counts failed attempts only, 10 per 5 minutes per client address, so the limit
never stands between somebody and a password they know. Password resets are
capped at 3 per 15 minutes per account rather than per caller, because the cost
of a reset falls on the account's owner, whose mailbox receives it.

**REST API under `/api/v1`** covering everything the web UI does, with personal
access tokens and service accounts for non-browser clients. WebDAV is at
`/dav/{slug}/` for mounting a project from a file manager.

**Operations endpoints.** Health, liveness, and readiness for orchestrators,
Prometheus metrics on request counts, upload bytes, and storage state, and
background jobs with per-job control and run history in the admin UI.

**Sortable, filterable tables.** Every list the server renders in full, which
is all of them except the audit log, sorts by clicking a column header and
filters as you type. It happens in the browser against rows already on the
page, so there is no round trip and no spinner.

Three details that took a fix each. Blanks sort last in both directions, so
descending "Last signed in" leads with the most recent rather than with every
account that has never signed in. Folders stay above files in the browser
however you sort, including by size, which is the grouping the server already
renders. And hiding a row with a filter unchecks it, so a bulk action can only
reach what is on screen.

The audit log is deliberately excluded: it paginates, and sorting one page of
results while presenting it as the whole set would be a lie.

**Admin settings across six pages**: Files, Sharing, Accounts, Storage, Mail,
and System. `/admin/settings` redirects to the first.

### Known limitations

- Single-tenant by design. One organisation per install. There is no
  `organizations` table and there will not be one.
- An access token stays valid for up to 15 minutes after a password reset
  revokes its session. This window is known and accepted.
- `features.enable_registration` defaults to `false`. Turning on OIDC does not
  by itself open self-registration.
- `server.trusted_proxies` must list your reverse proxy. The auth rate limits
  key on client address, so an empty list behind a proxy makes them
  ineffective.
- FileMonk does not terminate TLS. Run it behind a reverse proxy.
- No release has been restored from a backup end to end in a published drill.
  Read [Backups and restore drills](docs/content/operations/backups.md) and run
  the drill yourself before trusting an instance with data you cannot lose.

### Schema

22 migrations under `internal/database/migrations/`, numbered `000001_init` to
`000023_user_deletion`. The sequence skips `000009`, which was never used.
