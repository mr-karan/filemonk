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
an S3-compatible store (AWS, MinIO, R2, B2) or the local filesystem, chosen per
project. Configuration is a single HUML file plus environment variables.

The point of all this is not minimalism for its own sake. A file server is
infrastructure: it runs for years, somebody has to back it up, and every
feature that touches the bytes is a feature that can lose them. FileMonk keeps
the moving parts few enough to reason about: one binary, one database, one
object store. It spends its complexity budget on the parts that are easy to get
wrong silently: sharing semantics, retention, audit history, and backups that
are proven by restore drills rather than assumed.

![The file browser, folders, files and actions for the current project](screenshots/03-file-browser.png)

## What it does

### Sharing

Two mechanisms, because "send a link" and "work in this folder with someone"
are different problems.

**Share links** are public URLs for a file or a whole folder tree. Optional
bcrypt-hashed password, expiry date, and a download limit; revocation is
instant. Failed password attempts are rate-limited.

**Share grants** give a specific user or team access without a public URL:
viewer or editor, on a file or a cascading folder grant, visible and revocable
from the project's share page.

Both are covered in detail in [Sharing](features/sharing.md).

### Access control

Every project has members with roles:

| Role | Can |
|---|---|
| **Viewer** | View and download. |
| **Editor** | + Upload, create folders, rename, move, delete, share. |
| **Admin** | + Manage members, view the audit log, delete the project. |

The project owner is always admin; a system admin can enter any project.
**Teams** carry their own storage quota, file-size ceiling and retention
default on top of that. Where a user's team limits and the project's
limits disagree, the most restrictive one wins. See
[Roles & Teams](features/rbac.md).

### Files, retention and the trash

Every list sorts by clicking a column header and filters as you type, in the
browser, against the rows already on the page.

![Filtering the user list: four of twenty-three rows match](screenshots/11-table-filter.png)

Nested folders; rename, move, delete and bulk operations; filename search;
SHA-256 checksums recorded at upload and verified continuously in the
background. A sample of objects is re-read and hashed every 30 minutes, and a
mismatch is reported rather than quietly repaired, because neither side is
known to be the correct one.

Deletion is deliberately not immediate:

- A **TTL**, per file, per folder, or inherited from a team, moves a file to
  the trash when it expires, not to oblivion.
- The **trash** keeps it restorable for a retention window. Replacements retain
  [version history](features/versions.md), with 10 versions per file by default.
- Purged bytes are removed only after a grace period, so a database dump and
  an object copy taken hours apart still describe the same state. That property
  is what backups depend on.

Retention is configurable per instance; see
[Storage & Retention](features/storage.md).

### Uploads

Resumable uploads via [TUS](https://tus.io): an interrupted transfer continues
from the last received byte, with the checksum state carried across the resume,
so a connection that drops at 9 GB of a 10 GB file costs one gigabyte, not ten.
The browser uses this path, and so does everything else. There is a separate
simple endpoint for small files. Details in [Uploads](features/uploads.md).

### Storage

S3-compatible (AWS S3, MinIO, Cloudflare R2, Backblaze B2) or the local
filesystem, selected per project: hot data on fast disks, archives on cheap
object storage, from one instance. Downloads are served via presigned URLs, so
the bytes do not flow through the application. Storage locations are seeded
from the config file on first boot and managed through the admin UI afterwards.

### API and automation

Everything the web UI does is a REST endpoint under `/api/v1`. See the
[API overview](api/overview.md). For non-browser clients there are personal
access tokens, service accounts for machine-to-machine use, and the
[WebDAV](api/webdav.md) endpoint at `/dav/{slug}/` for mounting a project from
a file manager or editing files in place.

### Audit and activity

![The instance audit log, filterable by action, actor and project](screenshots/09-admin-audit.png)

Every file operation is logged: upload, download, rename, move, delete,
share created, share revoked, share accessed, member changes. Each entry
records the user, IP address and user agent, scoped to the project and
queryable by its admins.
Users get a lighter activity stream of what happened around the files they can
see.

### Operations

Health, liveness and readiness endpoints for orchestrators; Prometheus metrics
on request counts, upload bytes and storage state; background jobs with
per-job control and run history in the admin UI. The jobs reap expired files,
clean up objects and verify checksums.
[Monitoring](operations/monitoring.md) covers the
metrics worth alerting on; [Backups & Restore Drills](operations/backups.md)
covers the backup script and the drill that proves it.

## What it is not

Deliberately out of scope, because each one is a product of its own:

- Desktop sync clients. Upload and download only; WebDAV covers the
  mount-a-drive case.
- Collaborative editing or office suites.
- Full-text search over file *contents*. Search matches names.

## The 30-second tour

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
| [Features](features/sharing.md) | [Sharing](features/sharing.md), [roles and teams](features/rbac.md), [storage and retention](features/storage.md), [uploads](features/uploads.md). |
| [API](api/overview.md) | The [REST API](api/overview.md) and the [WebDAV](api/webdav.md) endpoint. |
| [Operations](operations/backups.md) | [Backups and restore drills](operations/backups.md), [monitoring](operations/monitoring.md). |

Start with [Getting started](getting-started.md). Before putting real data on
an instance, read [Deployment](deployment.md). Several of its warnings are
about things that cannot be fixed after the first boot.
