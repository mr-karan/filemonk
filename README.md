# FileMonk

FileMonk is self-hosted file sharing for a team: one Go binary, one PostgreSQL
database, and either an S3-compatible object store or the local filesystem.
The UI is server-rendered with Alpine.js and Oat CSS, so there is no separate
frontend build or dev server in production. It is not a Nextcloud replacement:
no calendar, no mail, no office suite, just projects, folders, files, and
control over who can reach them.

![The file browser: folders, files and actions for the current project](docs/content/screenshots/03-file-browser.png)

## What it does

- Projects with nested folders, rename, move, delete, name and metadata
  search, and SHA-256 checksums verified in the background.
- Search filters by MIME type, uploader, modified date, size, and
  file-or-folder type. Filters apply with the name search, before
  pagination, and the results stay bookmarkable.
- [File previews](docs/content/features/previews.md), including CSV/TSV tables,
  rendered Markdown, collapsible JSON, and ZIP entry browsing and downloads.
- [TUS 1.0 uploads](docs/content/features/uploads.md) with durable backend
  staging and browser reload recovery. Reselect the original file to resume
  from the server-confirmed offset. Completed uploads remain queryable for
  seven days, including after a lost final response.
- Upload conflict policies: replace existing, keep both, or skip existing.
  Set one as the batch default, then override it per file.
- Two ways to share: public share links (optional password, expiry, download
  limit, or write-only file drop) and share grants to specific users or teams,
  with no public URL.
- Role-based access per project (`viewer`, `editor`, `admin`) and per share
  (`viewer`, `uploader`, `editor`), plus custom roles and teams that carry
  their own storage quota, file-size ceiling, and retention defaults.
- TTL-based expiry into a recoverable trash, not immediate deletion.
- [File version history](docs/content/features/versions.md): replacing a file
  keeps the previous content as a version under the same file ID. FileMonk
  keeps 10 versions per file by default, including the current one.
- Every file operation is written to an audit log with the actor, IP address,
  and user agent.
- Storage is S3-compatible (AWS, MinIO, Cloudflare R2, Backblaze B2) or local
  disk, selected instance-wide.
- WebDAV for mounting a project as a drive, plus personal access tokens and
  service accounts for automation.
- Health, readiness, and Prometheus endpoints for whoever runs it.

## Quick start

### Docker Compose

```bash
git clone https://github.com/mr-karan/filemonk.git
cd filemonk
docker compose up -d
```

This starts PostgreSQL, SeaweedFS, and the server, and creates the first admin
account, `admin@example.com` / `devpass123`. Sign in at
http://localhost:8080 and change that password in **Account**. These are
development credentials from a public compose file.

### From source

Needs Go 1.26+, PostgreSQL 16+, [bun](https://bun.sh), and
[just](https://github.com/casey/just).

```bash
cp config.sample.huml config.huml
# edit auth.jwt_secret: openssl rand -base64 48
just dev
FILEMONK_ADMIN_PASSWORD=... just create-admin you@example.com
```

`just dev` starts PostgreSQL and SeaweedFS in Docker, runs `s3-init` to create
the bucket, and runs the server and asset watcher on the host. There is no
separate frontend port. The Go process renders every page.
For production, run `just build-prod` and deploy the resulting
`bin/filemonk-server` binary, or build the image from the `Dockerfile`.

## Configuration

FileMonk reads one HUML file. `config.sample.huml` in the repository root is
the annotated reference to copy from. Every key can also be set with an
environment variable prefixed `FILEMONK_`, with `__` marking each level of
nesting. See [Configuration](docs/content/configuration.md) for what must be
set before first boot, and [Deployment](docs/content/deployment.md) for the
decisions that are hard to undo afterward.

## Documentation

The full documentation lives under [docs/content](docs/content). Run
`just docs-dev` to serve it locally.

- [Architecture](docs/content/architecture.md): how the pieces fit, the
  request path, background jobs, and storage.
- [REST API](docs/content/api/overview.md) and
  [WebDAV](docs/content/api/webdav.md).
- [Deployment](docs/content/deployment.md): storage first-boot semantics, the
  encryption key, backups, and rollbacks that lose data.
- [Operations](docs/content/operations/backups.md): backups, restore drills,
  and [monitoring](docs/content/operations/monitoring.md).
- [Features](docs/content/features/sharing.md): sharing,
  [roles and teams](docs/content/features/rbac.md),
  [storage and retention](docs/content/features/storage.md),
  [uploads](docs/content/features/uploads.md),
  [version history](docs/content/features/versions.md), and
  [file previews](docs/content/features/previews.md).

## License

AGPL-3.0.
