---
title: Overview
---

# FileMonk

Self-hosted file sharing for teams. FileMonk is a focused alternative to
Nextcloud, with no calendars, no mail client, and no office suite. It handles
projects, folders, files, and access control.

FileMonk is one Go binary plus PostgreSQL. The same process serves the REST
API, the WebDAV endpoint, and the web interface. Pages are server-rendered
templates with Alpine.js and Oat CSS, with no separate SPA build or dev server.
Files live on an S3-compatible store (AWS S3, MinIO, Cloudflare R2, Backblaze
B2) or the local filesystem, selected instance-wide. Configuration uses an
optional HUML file and `FILEMONK_*` environment variables.

A file server is long-lived infrastructure that someone has to back up, and
every component that touches bytes can lose them. FileMonk keeps the moving
parts small: one binary, one database, and one storage backend. It puts its
effort into sharing semantics, retention, audit history, and backups verified
by restore drills.

![The file browser showing folders, files, and toolbar actions for the current project](screenshots/03-file-browser.png)

## What it does

### Sharing

Two mechanisms cover different workflows:

**Share links** are public URLs for a file or folder tree. They support an
optional bcrypt-hashed password, expiry date, download limit, or write-only
file drop mode. Revocation is immediate, failed password attempts are rate
limited, and unlocking a password-protected link sets a short-lived cookie so
browsers stream downloads straight to disk.

**Share grants** give a specific user or team access without a public URL:
`viewer`, `uploader`, `editor`, or a custom share role on a file or a cascading
folder grant. Grants are visible and revocable from the project's share dialog.

Both mechanisms are covered in [Sharing](features/sharing.md).

### Access control

Every project has members with roles:

| Role | Can |
|---|---|
| **Viewer** | View and download. |
| **Editor** | View, download, upload, create folders, rename, move, delete, and share. |
| **Admin** | All editor actions, plus manage members, purge trash, view the project audit log, and delete the project. |

Instance administrators can also define custom project and share roles under
**Administration > Roles**. The project owner is always an admin. An instance
administrator bypasses project permission checks and follows their grants on
`/shared` routes. **Teams** carry their own storage quota, file-size ceiling,
and retention default. When a user's team limits and the project's limits
disagree, the most restrictive one wins. See [Roles and teams](features/rbac.md).

### Files, previews, retention, and the trash

Long lists (projects, shared items, groups, and audit logs) page on the server
instead of stopping at a fixed row count. In-page tables (folder listings,
members, and the current page of users) sort by clicking a column header and
filter as you type in the browser.

![Filtering the user list: four of twenty rows match](screenshots/11-table-filter.png)

The browser supports nested folders, rename, single and bulk move, delete,
folder uploads, and streaming ZIP downloads for folders or up to 200 selected
items. Click a file to open an in-page preview, including sandboxed inline PDF
previews, CSV and TSV tables, rendered Markdown, collapsible JSON, and ZIP
entry browsing. See [File previews](features/previews.md).

![Moving selected entries to another folder](screenshots/12-move-dialog.png)

SHA-256 checksums are recorded at upload and verified continuously in the
background. A cursor-based job checks batches of objects every 30 minutes and
reports mismatches without altering either side, because the job cannot know
which copy is right.

Search matches names and filters results by MIME type, uploader, modified date,
size, and entry type before pagination. The URL keeps the active filters so
searches stay bookmarkable.

Deletion is not immediate:

- A **TTL** (per file, per folder, or inherited from a team) moves an expired
  file to the trash instead of deleting it outright.
- The **trash** keeps deleted entries restorable for a retention window.
  Replacing a file retains [version history](features/versions.md), keeping 10
  versions per file by default.
- Purged bytes remain in storage for a two-hour grace period so a database dump
  and an object backup taken in sequence stay consistent.

Retention is configurable per instance. See
[Storage and retention](features/storage.md).

### Uploads

Resumable uploads run over [TUS](https://tus.io) with durable backend staging.
An interrupted transfer continues from the last server-confirmed byte, with
checksum state carried across the resume. Authenticated browsers can upload
files or whole directory trees using **Upload folder** or drag-and-drop.
API clients can also send single-request multipart uploads to
`POST /api/v1/projects/{slug}/files`. Shared folder grants and public drop
links accept single-request multipart uploads.

When an uploaded name already exists, the upload follows the selected conflict
policy: replace existing (keeping the prior version), keep both by numbering
the new name, or skip existing. Set one policy for a batch and override it per
file. Details are in [Uploads](features/uploads.md).

### Storage

The instance selects one backend with `storage.default_backend`: S3-compatible
(AWS S3, MinIO, Cloudflare R2, Backblaze B2) or the local filesystem. Every
project uses the configured backend. S3 downloads redirect to two-minute
presigned URLs unless streamed for a limited share, a password-protected share,
or an inline PDF preview. Local files stream through FileMonk. One active
storage location exists per backend type, seeded from configuration on first
boot and managed in the admin UI afterward.

### Account, API, and automation

Every user has an **Account** page at `/account` to change a local password
(which signs out other sessions immediately) and manage personal access tokens
at `/tokens`. Personal access tokens support read-only or read-write access,
optional single-project binding, and explicit instance-admin scope.

![Account settings for changing a local password](screenshots/13-account.png)

Everything the web UI does is backed by `/api/v1`. See the
[REST API](api/overview.md) and the
[OpenAPI 3.1 contract](https://github.com/mr-karan/filemonk/blob/main/openapi.yaml).
For automation and mounted drives, FileMonk provides scoped personal access
tokens, service accounts, and [WebDAV](api/webdav.md) at `/dav/{slug}/`.

### Audit log

![The instance audit log, filterable by action, actor, and project](screenshots/09-admin-audit.png)

Every file operation is logged: upload, download, rename, move, delete, share
creation, share revocation, share access, and member changes. WebDAV operations
use the same action names as the REST API with `metadata.via` set to `webdav`.
Each entry records the actor, IP address, and user agent. Project members with
`audit.read` (`admin` by default) can inspect the project audit log at
`/p/{slug}/audit` or `GET /api/v1/projects/{slug}/audit`. Instance
administrators can search and export the instance-wide audit log at
`/admin/audit`.

### Operations

FileMonk exposes health, liveness, and readiness endpoints for orchestrators.
It exports Prometheus metrics for HTTP traffic, uploads, S3 and local storage
operations, database pool health, mail delivery, and data integrity. Six
background jobs run in-process with PostgreSQL leases and admin controls.
[Monitoring](operations/monitoring.md) covers the metrics and alerts.
[Backups and restore drills](operations/backups.md) covers incremental backups
and the automated restore drill.

## What it is not

See [Roadmap](roadmap.md) for planned direction and explicit non-goals. In
short, FileMonk does not include desktop sync clients, built-in SFTP, online
office editing, per-object KMS, or full-text search over file contents.

## Quick walkthrough

1. [Get a stack running](getting-started.md) with the standalone release
   Compose file, the development Compose stack, or `just dev`.
2. Sign in, create a project, and upload files or a folder through the browser.
3. Share an entry with a password-protected public link or a grant to a
   teammate.
4. Check the project audit log at `/p/{slug}/audit`, delete a file, and restore
   it from the trash.

## Documentation

| Page | What it covers |
|---|---|
| [Getting started](getting-started.md) | Release Compose, development stacks, creating the first administrator, seed data, and tests. |
| [Roadmap](roadmap.md) | Planned work and explicit non-goals. |
| [Architecture](architecture.md) | One-binary layout, request path, session renewal, storage, background jobs, and lock order. |
| [Configuration](configuration.md) | HUML files, environment-only startup, strict variable checks, and runtime settings. |
| [Deployment](deployment.md) | First-boot storage rules, encryption keys, `-migrate`, replicas, and rollback risks. |
| [Features](features/sharing.md) | [Sharing](features/sharing.md), [roles and teams](features/rbac.md), [storage and retention](features/storage.md), [uploads](features/uploads.md), [version history](features/versions.md), and [file previews](features/previews.md). |
| [API](api/overview.md) | The [REST API](api/overview.md) and [WebDAV](api/webdav.md). |
| [Operations](operations/backups.md) | [Backups and restore drills](operations/backups.md) and [monitoring](operations/monitoring.md). |

Start with [Getting started](getting-started.md). Before putting real data on
an instance, read [Deployment](deployment.md). Several of its warnings cover
choices that cannot be changed after first boot.
