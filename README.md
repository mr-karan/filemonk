<a href="https://zerodha.tech"><img src="https://zerodha.tech/static/images/github-badge.svg" align="right" /></a>

# FileMonk

FileMonk is self-hosted file sharing for a team. It runs as one Go binary with
one PostgreSQL database and either an S3-compatible object store or the local
filesystem. The UI uses server-rendered templates with Alpine.js and Oat CSS,
so production needs no separate frontend build or dev server. It is not a
Nextcloud replacement. There is no calendar, mail client, or office suite, only
projects, folders, files, and access control.

![The file browser showing folders, files, and toolbar actions for a project](docs/content/screenshots/03-file-browser.png)

## What it does

- Projects with nested folders, rename, single and bulk move, delete, folder
  uploads, streaming folder and selection ZIP downloads (up to 200 items), name
  and metadata search, and background SHA-256 verification.
- Search filters by MIME type, uploader, modified date, size, and entry type.
  Filters apply with the name search before pagination and stay in the URL.
- [File previews](docs/content/features/previews.md), including sandboxed
  inline PDF previews, CSV and TSV tables, rendered Markdown, collapsible JSON,
  and ZIP entry browsing and downloads.
- [TUS 1.0 uploads](docs/content/features/uploads.md) with durable backend
  staging and browser reload recovery. Reselect the original file to resume
  from the server-confirmed offset. Completed uploads stay queryable for seven
  days, and `POST /api/v1/projects/{slug}/files` accepts single-request
  multipart uploads for API automation.
- Upload conflict policies: replace existing, keep both, or skip existing. Set
  one as the batch default and override it per file.
- Two sharing models: public share links (optional password, expiry, download
  limit, or write-only file drop) and share grants to specific users or teams
  with no public URL.
- Role-based access per project (`viewer`, `editor`, `admin`) and per share
  (`viewer`, `uploader`, `editor`), plus custom roles and teams with storage
  quotas, file-size ceilings, and retention defaults.
- TTL-based expiry into a recoverable trash instead of immediate deletion.
- [File version history](docs/content/features/versions.md) keeps previous
  content under the same file ID when a file is replaced. The default limit is
  10 versions per file, including the current version.
- Invite-only accounts. An administrator invites each person; there is no
  public sign-up. [SSO through any OIDC provider](docs/content/features/authentication.md)
  (Zitadel, Keycloak, Google, and others) works alongside or instead of
  passwords, with a verified email required, an email domain allowlist checked
  on every sign-in, and optional self-registration for allowlisted domains.
- Self-service **Account** page (`/account`) for changing local passwords
  (ending other sessions) and managing scoped personal access tokens
  (read-only or read-write, optional single-project binding, and explicit
  instance-admin scope).
- Project audit log (`/p/{slug}/audit`) and instance audit log (`/admin/audit`)
  recording actor, action, IP address, and user agent for every file operation.
- Instance-wide storage on S3-compatible stores (AWS S3, MinIO, Cloudflare R2,
  Backblaze B2) or local disk.
- WebDAV mounts at `/dav/{slug}/`, an [OpenAPI 3.1 contract](openapi.yaml), and
  service accounts for automation.
- Health, readiness, and Prometheus metrics endpoints for operations.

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
the bucket, and starts the server and asset watcher on the host. There is no
separate frontend port because the Go process renders every page. For a
single-binary production build with embedded assets, run `just build-prod` to
produce `bin/filemonk-server`.

## Configuration

FileMonk reads an optional HUML file passed with `-config` and overrides values
with `FILEMONK_*` environment variables, using `__` between nesting levels. You
can omit `-config` to run from environment variables and defaults alone.
Startup fails if an unrecognized `FILEMONK_*` variable is set.

Copy [`config.sample.huml`](config.sample.huml) as a starting point. Run
`filemonk-server -migrate` to apply embedded database migrations and exit. See
[Configuration](docs/content/configuration.md) for all keys and
[Deployment](docs/content/deployment.md) for first-boot and operational rules.

## Documentation

The full documentation lives in [docs/content](docs/content). Run
`just docs-dev` to serve it locally.

- [Getting started](docs/content/getting-started.md): release Compose,
  development stacks, seeding, and tests.
- [Architecture](docs/content/architecture.md): request path, session renewal,
  storage, background jobs, and lock order.
- [REST API](docs/content/api/overview.md), [OpenAPI 3.1](openapi.yaml), and
  [WebDAV](docs/content/api/webdav.md).
- [Deployment](docs/content/deployment.md): first-boot storage rules,
  encryption keys, replica behavior, and rollback risks.
- [Operations](docs/content/operations/backups.md): incremental backups,
  restore drills, and [monitoring](docs/content/operations/monitoring.md).
- [Features](docs/content/features/sharing.md): sharing,
  [roles and teams](docs/content/features/rbac.md),
  [storage and retention](docs/content/features/storage.md),
  [uploads](docs/content/features/uploads.md),
  [version history](docs/content/features/versions.md), and
  [file previews](docs/content/features/previews.md).
- [Roadmap](docs/content/roadmap.md): planned work and explicit non-goals.

## License

AGPL-3.0.
