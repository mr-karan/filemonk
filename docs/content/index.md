---
title: Overview
---

# FileMonk

Self-hosted file sharing for teams. A focused alternative to Nextcloud, no
calendars, no mail, no bloat. Just files, folders, and fine-grained access
control.

FileMonk is one Go binary plus PostgreSQL. The same process serves the REST
API, the WebDAV endpoint, and the web interface. The pages are server-rendered
templates, not a separate SPA with its own build and dev server. Files live on
an S3-compatible store (AWS, MinIO, R2, B2) or the local filesystem, selected
instance-wide. Configuration is a single HUML file plus environment variables.

The point of all this is not minimalism for its own sake. A file server is
infrastructure. It runs for years, somebody has to back it up, and every
feature that touches the bytes is a feature that can lose them. FileMonk keeps
the moving parts few enough to reason about: one binary, one database, one
object store. It spends its complexity budget on the parts that are easy to
get wrong silently, such as sharing semantics, retention, audit history, and
backups proven by restore drills rather than assumed.

![The file browser, folders, files and actions for the current project](screenshots/03-file-browser.png)

## What it does

### Sharing

Two mechanisms, because "send a link" and "work in this folder with someone"
are different problems.

**Share links** are public URLs for a file or a whole folder tree. Optional
bcrypt-hashed password, expiry date, and a download limit. Revocation is
instant. Failed password attempts are rate-limited.

**Share grants** give a specific user or team access without a public URL:
`viewer`, `uploader`, `editor`, or a custom share role, on a file or a
cascading folder grant, visible and revocable from the project's share page.

Both are covered in detail in [Sharing](features/sharing.md).

### Access control

Every project has members with roles:

| Role | Can |
|---|---|
| **Viewer** | View and download. |
| **Editor** | View, download, upload, create folders, rename, move, delete, and share. |
| **Admin** | All editor actions, plus manage members, purge trash, view the audit log, and delete the project. |

Instance administrators can also define custom project and share roles under
**Administration > Roles**. The project owner is always an admin. An instance
administrator bypasses project permission checks, and follows their grants on
`/shared` routes. **Teams** carry their own storage quota, file-size ceiling,
and retention default on top of that. Where a user's team limits and the
project's limits disagree, the most restrictive one wins. See
[Roles & teams](features/rbac.md).

### Files, retention and the trash

Long lists (projects, shared items, groups, and the audit log) page on the
server instead of capping at a fixed row count. In-page tables (such as folder
listings, members, and the current page of users) sort by clicking a column
header and filter as you type in the browser.

![Filtering the user list: four of twenty rows match](screenshots/11-table-filter.png)

The browser supports nested folders, with rename, move, delete, and bulk
operations. SHA-256 checksums are recorded at upload and verified continuously
in the background. A cursor-based job checks batches of objects every 30
minutes, and a mismatch is reported rather than quietly repaired, because
neither side is known to be the correct one.

Search matches names, and the server filters the results by MIME type,
uploader, modified date, size, and whether the entry is a file or a folder.
Filters apply before pagination, so a page of results is a page of the whole
match set. The URL carries the filters, which makes a search bookmarkable.

Deletion is deliberately not immediate:

- A **TTL**, per file, per folder, or inherited from a team, moves a file to
  the trash when it expires, not to oblivion.
- The **trash** keeps it restorable for a retention window. Replacements retain
  [version history](features/versions.md), with 10 versions per file by default.
- Purged bytes are removed only after a grace period, so a database dump and
  an object copy taken hours apart still describe the same state. That property
  is what backups depend on.

Retention is configurable per instance. See
[Storage & Retention](features/storage.md).

### Uploads

Resumable uploads run over [TUS](https://tus.io) with durable backend staging.
An interrupted transfer continues from the last server-confirmed byte, with the
checksum state carried across the resume, so a connection that drops at 9 GB of
a 10 GB file costs one gigabyte, not ten. Authenticated project uploads use
TUS. Shared folder grants and public drop links accept single-request multipart
uploads.

An upload whose name already exists follows the conflict policy the uploader
picked. FileMonk can replace the existing file and keep the old content as a
version, keep both by numbering the new name, or skip the upload. The choice
applies to a whole batch, and a queued file can override it. Details in
[Uploads](features/uploads.md).

### Storage

The instance chooses one backend with `storage.default_backend`:
S3-compatible (AWS S3, MinIO, Cloudflare R2, Backblaze B2) or the local
filesystem. Every project on that instance uses the configured backend, and
project settings cannot override it. S3 downloads redirect to two-minute
presigned URLs, so the bytes do not flow through the application. Local files
stream through FileMonk. One active storage location exists per backend type,
seeded from the config file on first boot and managed through the admin UI
afterward.

### API and automation

Everything the web UI does is a REST endpoint under `/api/v1`. See the
[API overview](api/overview.md). For non-browser clients there are personal
access tokens, service accounts for machine-to-machine use, and the
[WebDAV](api/webdav.md) endpoint at `/dav/{slug}/` for mounting a project from
a file manager or editing files in place.

### Audit and activity

![The instance audit log, filterable by action, actor and project](screenshots/09-admin-audit.png)

Every file operation is logged: upload, download, rename, move, delete,
share created, share revoked, share accessed, and member changes. WebDAV
operations use the same action names as the REST API with `metadata.via` set to
`webdav`. Each entry records the user, IP address, and user agent, scoped to
the project and queryable by its admins. Users get a lighter activity stream of
what happened around the files they can see.

### Operations

FileMonk exposes health, liveness, and readiness endpoints for orchestrators.
It reports Prometheus metrics on request counts, upload bytes, and storage
state, and it runs six background jobs with per-job control and run history in
the admin UI. The jobs reap expired files, clean up objects and expired upload
sessions, clean up expired tokens and old job runs, and verify checksums.
[Monitoring](operations/monitoring.md) covers the
metrics worth alerting on. [Backups & Restore Drills](operations/backups.md)
covers the backup script and the drill that proves it.

## What it is not

Deliberately out of scope, because each one is a product of its own:

- Desktop sync clients. Upload and download only. WebDAV covers the
  mount-a-drive case.
- Collaborative editing or office suites.
- Full-text search over file *contents*. Search matches names.

## Quick walkthrough

1. [Get a stack running](getting-started.md) with `just dev` on a laptop, or
   the whole thing in Docker Compose.
2. Sign in, create a project, upload a file through the browser.
3. Share it: a public link with a password and expiry, or a grant to a teammate.
4. Watch it show up in the audit log, and in the trash after you delete it,
   still restorable until retention passes.

## Documentation

| Page | What it covers |
|---|---|
| [Getting started](getting-started.md) | Prerequisites, the two development stacks, the first administrator, seed data. |
| [Architecture](architecture.md) | How the pieces fit: server, database, storage, jobs. |
| [Configuration](configuration.md) | The HUML config file, environment variables, and what lives in the admin UI instead. |
| [Deployment](deployment.md) | The decisions that are hard to undo: storage first-boot semantics, the encryption key, rollbacks that lose data, backups. |
| [Features](features/sharing.md) | [Sharing](features/sharing.md), [roles and teams](features/rbac.md), [storage and retention](features/storage.md), [uploads](features/uploads.md), [version history](features/versions.md), [file previews](features/previews.md). |
| [API](api/overview.md) | The [REST API](api/overview.md) and the [WebDAV](api/webdav.md) endpoint. |
| [Operations](operations/backups.md) | [Backups and restore drills](operations/backups.md), [monitoring](operations/monitoring.md). |

Start with [Getting started](getting-started.md). Before putting real data on
an instance, read [Deployment](deployment.md). Several of its warnings are
about things that cannot be fixed after the first boot.
