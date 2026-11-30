<a href="https://zerodha.tech"><img src="https://zerodha.tech/static/images/github-badge.svg" align="right" /></a>

# FileMonk

FileMonk is self-hosted file sharing for teams. Keep project files in one place,
share them with people inside or outside your organisation, and control who can
view, upload, or change them.

It is a focused file server, not a suite like Nextcloud. There is no calendar,
mail client, or office editor, only projects, folders, files, and access
control. One Go binary serves the web interface, REST API, and WebDAV, backed by
PostgreSQL and either an S3-compatible store or local disk.

![The file browser showing folders, files, and toolbar actions for a project](docs/content/screenshots/03-file-browser.png)

## Features

### Sharing and access

- **Public links and private grants:** [Share](docs/content/features/sharing.md)
  a file or folder with a public link (optional password, expiry, download
  limit, or write-only file drop), or grant access directly to specific users or
  teams with no public URL.
- **Roles and teams:** Built-in roles per project (`viewer`, `editor`, `admin`)
  and per share (`viewer`, `uploader`, `editor`), plus
  [custom roles and teams](docs/content/features/rbac.md) with storage quotas,
  file-size ceilings, and retention defaults.
- **Audit logs:** Project (`/p/{slug}/audit`) and instance (`/admin/audit`) logs
  record the actor, action, IP address, and user agent for every file operation.

### Uploads and files

- **Resumable and automated uploads:** [TUS 1.0 uploads](docs/content/features/uploads.md)
  stage bytes durably in storage and recover across browser reloads (reselect
  the original file to resume from the server-confirmed offset). Completed
  uploads stay queryable for seven days, and
  `POST /api/v1/projects/{slug}/files` accepts single-request multipart uploads.
- **Conflict policies:** Choose whether duplicate names replace existing files,
  keep both, or skip. Set a default for the batch and override it per file.
- **Folders, search, and ZIPs:** Nested folders, rename, single and bulk move,
  folder uploads, and streaming ZIP downloads for folders or up to 200 selected
  items. Filter searches by name, MIME type, uploader, modified date, size, and
  entry type before pagination, with active filters kept in the URL.
- **In-browser previews:** [File previews](docs/content/features/previews.md)
  cover sandboxed inline PDFs, CSV and TSV tables, rendered Markdown,
  collapsible JSON, and ZIP entry browsing and downloads.
- **Versions and recoverable trash:** [File version history](docs/content/features/versions.md)
  keeps previous content under the same file ID when a file is replaced (10
  versions by default, including the current one).
  [TTL expiry](docs/content/features/storage.md) moves files into a recoverable
  trash instead of deleting them outright.

### Sign-in and accounts

- **Invite-only accounts:** An administrator invites each person; there is no
  public sign-up.
- **OIDC single sign-on:** [SSO through any OIDC provider](docs/content/features/authentication.md)
  (Zitadel, Keycloak, Google, and others) works alongside or instead of
  passwords. Every sign-in requires a verified email and checks the email domain
  allowlist, with optional self-registration for allowlisted domains.
- **Account and tokens:** Users change local passwords on the **Account** page
  (`/account`), ending other sessions, and manage scoped personal access tokens
  (read-only or read-write, optional single-project binding, and explicit
  instance-admin scope).
- **API and WebDAV:** [WebDAV](docs/content/api/webdav.md) mounts at
  `/dav/{slug}/`, an [OpenAPI 3.1 contract](openapi.yaml), and service accounts
  for automation.

### Operations

- **Storage backends:** Store files instance-wide on an S3-compatible object
  store (AWS S3, SeaweedFS, MinIO, Cloudflare R2, Backblaze B2) or local disk.
- **Integrity checks:** Background SHA-256 verification checks stored objects
  against recorded checksums.
- **Observability and backups:** Health, readiness, and Prometheus metrics
  endpoints (see [monitoring](docs/content/operations/monitoring.md)), plus
  [incremental backups and restore drills](docs/content/operations/backups.md).

## Quick start

### Docker Compose (recommended)

Run a release image from `ghcr.io/mr-karan/filemonk` (`linux/amd64` and
`linux/arm64`) without cloning the repository. Download
[`deploy/docker-compose.yml`](deploy/docker-compose.yml) into an empty
directory, generate the required secrets in `.env`, create the first
administrator, and start the stack:

```bash
mkdir filemonk && cd filemonk
curl -fsSLO https://raw.githubusercontent.com/mr-karan/filemonk/main/deploy/docker-compose.yml

cat > .env <<EOF
POSTGRES_PASSWORD=$(openssl rand -hex 32)
S3_SECRET_ACCESS_KEY=$(openssl rand -hex 32)
FILEMONK_JWT_SECRET=$(openssl rand -hex 32)
FILEMONK_ENCRYPTION_KEY=$(openssl rand -base64 32)
EOF
chmod 600 .env

FILEMONK_ADMIN_PASSWORD=change-this-password \
  docker compose run --rm -e FILEMONK_ADMIN_PASSWORD api -create-admin you@example.com
docker compose up -d --wait
```

Open `http://localhost:8080` and sign in as the administrator you just created.

Compose runs database migrations through the `migrate` service before creating
the administrator or starting the server. Ports bind to `127.0.0.1:8080` and
`127.0.0.1:9000` for a reverse proxy. Set `FILEMONK_BASE_URL` and
`FILEMONK_S3_PUBLIC_ENDPOINT` in `.env` when serving users behind a proxy.

Prebuilt `filemonk-server` binaries for Linux and macOS (`amd64` and `arm64`)
with `checksums.txt` are also published on each GitHub Release.

### Development stack (Docker Compose)

For local development from a clone, the root `docker-compose.yml` builds the
server image once and starts PostgreSQL, SeaweedFS, migrations, and seeded
development accounts:

```bash
git clone https://github.com/mr-karan/filemonk.git
cd filemonk
docker compose up -d
```

This creates `admin@example.com` with password `devpass123`. Sign in at
`http://localhost:8080` and change the password on the **Account** page. Do not
use the root `docker-compose.yml` in production because its credentials are
public.

### From source

Requires Go 1.26+, [bun](https://bun.sh), [just](https://github.com/casey/just),
and Docker for PostgreSQL and SeaweedFS.

```bash
cp config.sample.huml config.huml
# Edit auth.jwt_secret with the output of: openssl rand -base64 48
just dev                                                 # terminal 1
FILEMONK_ADMIN_PASSWORD=... just create-admin you@example.com  # terminal 2
```

`just dev` starts PostgreSQL and SeaweedFS in Docker, runs `s3-init` to create
the bucket, and starts the server and asset watcher on the host. The Go process
renders every page, so there is no separate frontend port. Run `just build-prod`
to build a single production binary with embedded assets at
`bin/filemonk-server`.

## Configuration

FileMonk reads an optional HUML file passed with `-config` and overrides values
with `FILEMONK_*` environment variables, using `__` between nesting levels. Omit
`-config` to run from environment variables and defaults alone. Startup fails if
an unrecognised `FILEMONK_*` variable is set.

Copy [`config.sample.huml`](config.sample.huml) as a starting point. Run
`filemonk-server -migrate` to apply embedded database migrations and exit. See
[Configuration](docs/content/configuration.md) for all keys and
[Deployment](docs/content/deployment.md) for first-boot and operational rules.

## Documentation

Read the full documentation at
[mr-karan.github.io/filemonk](https://mr-karan.github.io/filemonk/), or browse
the source in [docs/content](docs/content) (`just docs-dev` serves it locally).

- [Getting started](docs/content/getting-started.md): release Compose,
  development stacks, seeding, and tests.
- [Architecture](docs/content/architecture.md): request path, session renewal,
  storage, background jobs, and lock order.
- [REST API](docs/content/api/overview.md), [OpenAPI 3.1](openapi.yaml), and
  [WebDAV](docs/content/api/webdav.md).
- [Deployment](docs/content/deployment.md): first-boot storage rules,
  encryption keys, replica behaviour, and rollback risks.
- [Operations](docs/content/operations/backups.md): incremental backups,
  restore drills, and [monitoring](docs/content/operations/monitoring.md).
- [Features](docs/content/features/sharing.md): sharing,
  [roles and teams](docs/content/features/rbac.md),
  [authentication](docs/content/features/authentication.md),
  [storage and retention](docs/content/features/storage.md),
  [uploads](docs/content/features/uploads.md),
  [version history](docs/content/features/versions.md), and
  [file previews](docs/content/features/previews.md).
- [Roadmap](docs/content/roadmap.md): planned work and explicit non-goals.

## Contributing and security

See [CONTRIBUTING.md](CONTRIBUTING.md) for project scope, local development
setup, and pull request guidelines.

To report a vulnerability, follow [SECURITY.md](SECURITY.md) rather than opening
a public issue.

## Licence

[AGPL-3.0](LICENSE).
