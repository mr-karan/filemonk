# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
FileMonk uses [semantic versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Added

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

**Reset and dev workflow.** `just dev` starts MinIO and its bucket initializer
alongside the database, which the default configuration expects.

**Documentation.** Every page was rewritten for plainer English and checked
against the code. `docs/deploying.md` moved to `docs/content/deployment.md`, so
it lives in the documentation tree with every other page. Links from the README
changed with it.

### Removed

**The scratch-file and S3 multipart upload pipeline.** Every session is staged.
Sessions from the earlier pipeline end at the staging migration and are
uploaded again. Open S3 multipart uploads they leave behind fall to the
bucket's lifecycle rule.

### Fixed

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
