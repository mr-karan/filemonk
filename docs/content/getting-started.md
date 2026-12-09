---
title: Getting started
---

# Getting started

Three ways to run FileMonk: the standalone release Compose file (no git clone),
the local host development loop (`just dev`), or the full development Compose
stack (`just dev-docker`). Every path serves FileMonk at
`http://localhost:8080`.

The development targets below are defined in the repository's `justfile`. If a
target fails, check `justfile` for the exact commands.

---

## Quick start without cloning (release Compose)

Use [`deploy/docker-compose.yml`](https://raw.githubusercontent.com/mr-karan/filemonk/main/deploy/docker-compose.yml)
to run published multi-arch images (`linux/amd64` and `linux/arm64`) from
`ghcr.io/mr-karan/filemonk`:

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

The `migrate` service runs `filemonk-server -migrate` before `-create-admin` or
`api` starts. Ports bind to `127.0.0.1:8080` and `127.0.0.1:9000` for a reverse
proxy. Set `FILEMONK_BASE_URL` and `FILEMONK_S3_PUBLIC_ENDPOINT` in `.env` when
serving browsers behind a proxy.

You can also download prebuilt `filemonk-server` archives and `checksums.txt`
for Linux and macOS (`amd64` and `arm64`) from GitHub Releases.

---

## Prerequisites for development

| Tool | Version | Why |
|---|---|---|
| [Docker](https://docs.docker.com/get-docker/) | any recent | Runs PostgreSQL (`postgres:17-alpine`) and SeaweedFS, or the whole stack. FileMonk requires PostgreSQL 16 or newer. |
| [just](https://github.com/casey/just) | any recent | Command runner for development, seeding, and test targets. |
| [Go](https://go.dev/dl/) | 1.26+ | Required by `go.mod`. Needed for `just dev`, `just create-admin`, and `just seed`. Not needed for `docker compose up -d`. |
| [bun](https://bun.sh) | any recent | Frontend asset pipeline (`ui/`). Not needed for the Docker path. |

Path A needs the full toolchain. Path B needs only Docker and `just`.

---

## The config file

For `just dev`, the server reads `config.huml`, which is gitignored. Copy the
sample:

```bash
cp config.sample.huml config.huml
```

The sample defaults already point at the Docker Compose database
(`postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable`) and
local storage under `data/storage`. Change `auth.jwt_secret` before starting:

```bash
# Generate a value for auth.jwt_secret
openssl rand -base64 48
```

!!! warning "The sample JWT secret is refused at startup"
    `config.sample.huml` ships with `jwt_secret: "change-this-in-production"`.
    The server refuses to start with that value because anyone holding it can
    sign a session token for any account.

You can also omit `-config` and configure FileMonk through `FILEMONK_*`
environment variables alone. Both `docker-compose.yml` and
`deploy/docker-compose.yml` configure the container through environment
variables without a HUML file.

---

## Path A: `just dev`, containers for dependencies and server on the host

```bash
just dev
```

This runs `docker compose up -d --wait db seaweedfs` and
`docker compose run --rm --no-deps -T s3-init`, starts the frontend asset
watcher (`just dev-assets`), and runs `go run ./cmd/server -config config.huml`.
Files land on the **local** backend under `data/storage`.

SeaweedFS starts on this path too. See **The server stops, complaining about
the S3 bucket** under First-run failure modes below for why.

Pick this path while working on code. There is no separate frontend dev server.
Templates re-parse per request and the watcher rebuilds `ui/dist` on save, so
only Go edits need a restart.

Narrower targets exist for smaller loops: `just dev-backend` (server only,
assumes `ui/dist` is built) and `just dev-assets` (watcher only). On a fresh
checkout, run `just build-assets` before `just dev-backend`.

## Path B: `just dev-docker`, the whole stack in Compose

```bash
just dev-docker
```

This starts the stack, waits until the server is healthy, and creates
`alex@example.com` inside the server image, so Go is not needed. The root
`docker-compose.yml` builds the server image once and shares it across
`migrate`, `seed`, `seed-outsider`, and `api`:

| Service | What it does |
|---|---|
| `db` | PostgreSQL 17. |
| `seaweedfs` | SeaweedFS in `mini` mode, serving the S3 API on `127.0.0.1:9000`. |
| `s3-init` | Runs `amazon/aws-cli` to wait for the S3 API, create the `filemonk` bucket once, and exit. |
| `migrate` | Builds the server image and runs `filemonk-server -migrate`, then exits. |
| `seed` | Creates the first administrator (`admin@example.com`), then exits. |
| `seed-outsider` | Creates `sam@example.com` with no project membership for browser tests, then exits. |
| `api` | Runs the server on `127.0.0.1:8080` against SeaweedFS so this path exercises the S3 backend. |

Pick this path when testing S3-specific behavior or running without Go and bun
installed.

!!! note
    The first `docker compose up -d` builds the image. Later runs reuse it. Run
    `docker compose build` after changing code, or `just reseed` to rebuild
    from scratch.

---

## The first administrator

FileMonk has no open registration endpoint, and user-creation APIs require an
instance administrator. Create the first administrator before signing in.

**Path A** uses the `create-admin` target:

```bash
FILEMONK_ADMIN_PASSWORD=... just create-admin you@example.com "Your Name"
```

The password comes from `FILEMONK_ADMIN_PASSWORD`. The name defaults to the
email when omitted. Running `-create-admin` again updates the existing account's
password, so it also acts as a recovery command. Pass `-admin=false` to create a
regular account:

```bash
FILEMONK_ADMIN_PASSWORD=... go run ./cmd/server -config config.huml \
  -create-admin teammate@example.com -admin-name "Teammate" -admin=false
```

To run database migrations alone before creating an account or starting the
server, run:

```bash
go run ./cmd/server -config config.huml -migrate
```

**Path B** creates `admin@example.com` with password `devpass123` through the
`seed` service. That credential is public because it is in `docker-compose.yml`,
so use it only on localhost.

Sign in at `http://localhost:8080`. You can change your local password later on
the **Account** page (`/account`).

---

## Seed data

### `just seed`, the browser-test accounts

Creates `alex@example.com` (admin) and `sam@example.com` (regular user), both
with password `devpass123`. The Playwright suite signs in as these accounts.
Re-running `just seed` resets their passwords safely.

### `just seed-dev`, a populated stack

Runs `./scripts/seed-dev.sh` against `http://localhost:8080` (pass another base
URL as an argument). It creates:

- Around 20 people and three teams (Engineering, Design, and Operations), each
  with a quota, a file-size ceiling, and a retention default.
- Five projects (Platform, Brand, Finance, Company Handbook, Archive 2025) with
  members, nested folders, and sample files of several types.
- Share links, including a password-protected link, and share grants.
- A populated trash and audit log.

Everything goes through the HTTP API, including TUS uploads, so objects,
checksums, and audit entries are real. Re-running tops up missing items without
duplicating existing ones.

### `just reseed`, throw it away and start again

```bash
just reseed
```

Runs `docker compose down -v`, rebuilds the stack, waits for `/health`, and
runs `./scripts/seed-dev.sh`.

!!! warning "`reseed` destroys the database and object store"
    `docker compose down -v` deletes the PostgreSQL and SeaweedFS volumes. Run
    it only on a development stack.

---

## Running the tests

| Target | What it runs | Needs |
|---|---|---|
| `just test-frontend-unit` | `bun test src/js`: pure sorting, filtering, and client helpers. | Nothing running. |
| `just test-backend` | `go test -v ./...`: Go unit and handler tests. | The `db` container (`filemonk_test` database). |
| `just test-e2e-backend` | `go test -v ./internal/e2e/...`: backend end-to-end tests. Creates `filemonk_test` if needed. | The `db` container. |
| `just test-e2e-frontend` | `bun run test:e2e`: Playwright suite signed in as `alex@example.com` and `sam@example.com`. Runs `just seed` first. | A running server from `just dev` or `just dev-docker`. |
| `just test` | `test-frontend-unit`, `test-backend`, and `test-e2e-backend` in order. | The `db` container. Does not run Playwright. |

`test-backend` and `test-e2e-backend` connect to `localhost:5432` by default.
Set `TEST_DATABASE_URL` to point them at another database. Neither needs
SeaweedFS because storage tests run against a local temporary directory.

---

## First-run failure modes

**403 `cross-origin request rejected` on login or upload.**
CSRF protection compares unsafe browser requests against `server.base_url`. On
localhost the sample value matches. Behind a reverse proxy, set
`server.base_url` to the exact URL browsers reach, not an internal container
address. See [Deployment](deployment.md).

**Startup fails with `unknown FileMonk environment variable(s)`.**
Nested keys require a double underscore between each level:
`FILEMONK_DATABASE__URL`, `FILEMONK_AUTH__JWT_SECRET`,
`FILEMONK_STORAGE__S3__BUCKET`. A single underscore like
`FILEMONK_AUTH_JWT_SECRET` or a typo in a key name causes startup to exit with
an error. The only exception is `FILEMONK_ADMIN_PASSWORD`, which is read by
`-create-admin`. Check **Administration > Settings > System** to confirm where
each secret came from.

**The server stops, complaining about the S3 bucket.**
The S3 backend verifies that its bucket exists on startup and exits if it does
not. In Compose, `s3-init` creates the bucket before `api` starts. If you run
`docker compose up -d api` alone on a fresh volume, the bucket may not exist
yet. Start the full stack with `just dev-docker`.

This can also happen on Path A if an earlier `just dev-docker` run seeded an S3
location in the shared Compose database. Once an active S3 location exists in
`storage_locations`, every server start connects to it even when `config.huml`
sets `storage.default_backend: "local"`. `just dev` starts SeaweedFS for this
reason.

**Port collisions on 5432 and 9000.**
The development Compose file binds PostgreSQL to `127.0.0.1:5432` and SeaweedFS
to `127.0.0.1:9000`. Stop conflicting local services or change the port
mappings.

**The JWT secret error.**
The server refuses the sample value from `config.sample.huml`. Generate a
random secret of at least 32 characters.

---

## My files

To give each person a private workspace, go to **Administration > Settings >
Files** and turn on **Enable My files**. The workspace is created when a
person first opens **My files** in the sidebar. They can upload, use WebDAV,
and share individual files or folders. Only the owner can browse the workspace.

Turning the setting off hides the sidebar entry and stops new workspaces
from being created. Owners can still find their existing space in **All
projects**. See [Roles and access](features/rbac.md) for offboarding.

## Where to go next

- [Configuration](configuration.md): every key, environment variable mapping,
  and runtime settings.
- [Architecture](architecture.md): request path, session renewal, database
  schema, storage backends, and background jobs.
- [Deployment](deployment.md): required reading before storing real data.
