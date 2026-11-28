---
title: Getting started
---

# Getting started

Two ways to run FileMonk on a development machine, and what to do the first
time each one comes up. Both end with a server on
[http://localhost:8080](http://localhost:8080) and a way to sign in.

Everything below runs through `just` targets defined in the repository's
`justfile`. If a command here fails, check that file first. It is the
authority on what each target does.

---

## Prerequisites

| Tool | Version | Why |
|---|---|---|
| [Docker](https://docs.docker.com/get-docker/) | any recent | Runs PostgreSQL, and on one path the whole stack. You do not install PostgreSQL yourself. The compose file runs `postgres:17-alpine`. FileMonk itself requires 16 or newer. |
| [just](https://github.com/casey/just) | any recent | Command runner. Every workflow here is a `just` target. |
| [Go](https://go.dev/dl/) | 1.26+ | What `go.mod` requires. Needed for the `just dev` path, and for `just create-admin` / `just seed`, which run the server from source. Not needed for `just dev-docker`: the image compiles Go inside Docker. |
| [bun](https://bun.sh) | any recent | Frontend asset pipeline (`ui/`). Not needed on the `just dev-docker` path for the same reason. |

As a rule, Path A needs the full toolchain. Path B needs only Docker and
`just`.

---

## The config file

The server reads `config.huml`, which is gitignored. Copy the sample:

```bash
cp config.sample.huml config.huml
```

The sample's defaults already point at the Docker Compose database
(`postgres://filemonk:devpassword@localhost:5432`) and at local storage under
`data/storage`, so for the `just dev` path the only value you *must* change is
the JWT secret:

```bash
# auth.jwt_secret: generate one, do not keep the sample value
openssl rand -base64 48
```

!!! warning "The sample JWT secret is refused, not warned about"
    `config.sample.huml` ships with `jwt_secret: "change-this-in-production"`.
    The server refuses to start on that exact value. It is published in the
    repository, so anyone holding it can mint a session token for any account.
    A startup error mentioning the sample value means exactly what it says.

The compose stack does not read `config.huml`. It configures the container
entirely through environment variables, so on the `just dev-docker` path you
can leave the file untouched.

---

## Path A: `just dev`, containers for the database, everything else on the host

```bash
just dev
```

This runs `docker compose up -d --wait db seaweedfs` and
`docker compose run --rm --no-deps -T s3-init` (the database and the object
store, with its bucket created once), an asset watcher (`just dev-assets`,
rebuilding `ui/dist` on save), and the server (`just dev-backend`, `go run`
with `config.huml`). Files land on the **local** backend under `data/storage`,
per the sample config.

SeaweedFS must also be running, even on this path. See **The server starts,
then stops, complaining about the S3 bucket** under First-run failure modes
below for why, and what breaks if it is not.

Pick this path when you are working on the code. There is no frontend dev
server and no second port. The Go process renders every page. Templates
re-parse per request, and the watcher rebuilds CSS/JS on save, so only Go
changes need a restart.

Two smaller targets exist for narrower loops: `just dev-backend` (server only,
assumes assets are already built) and `just dev-assets` (watcher only). If you
start the backend on a fresh checkout without ever building assets, the pages
will be missing their CSS and JS. Run `just build-assets` once, or use
`just dev`.

## Path B: `just dev-docker`, the whole stack in Compose

```bash
just dev-docker
```

This is `docker compose up -d` followed by `just seed`. The stack:

| Service | What it is |
|---|---|
| `db` | PostgreSQL 17. |
| `seaweedfs` | SeaweedFS in `mini` mode, serving the S3 API on `localhost:9000` with credentials from the compose `seaweedfs_s3` config. |
| `s3-init` | Runs `amazon/aws-cli` to wait for the S3 API, create the `filemonk` bucket once, and exit. |
| `seed` | Runs migrations and creates the first administrator, then exits. |
| `seed-outsider` | Creates a second account, `sam@example.com`, with no project membership, then exits. Browser tests use it to check authorization for someone outside a project. |
| `api` | The server, built from the `Dockerfile`, on `localhost:8080`. Storage is S3 against SeaweedFS on purpose. Local storage is what runs on a developer's machine, so this path needs something that exercises the S3 code. |

Pick this path when you want the closest thing to a deployed instance, when
you are touching S3-specific behavior, or when you don't want Go and bun
installed. The image builds both the frontend assets and the binary inside
Docker (multi-stage), so the host only needs Docker.

!!! note
    The first `docker compose up -d` builds the image, which takes a while.
    Subsequent runs reuse it. Use `docker compose build` to rebuild after
    changing code, or `just reseed` to rebuild from scratch.

---

## The first administrator

There is no registration endpoint, and every user-creation API requires an
admin to call it, so a fresh instance has no way to sign in until one exists.

**Path A** (and any deployment) uses the `create-admin` target:

```bash
FILEMONK_ADMIN_PASSWORD=... just create-admin you@example.com "Your Name"
```

The password comes from the `FILEMONK_ADMIN_PASSWORD` environment variable.
The target refuses to run without it. The name is optional (it defaults to the
email). The command creates *or updates* the account, so it also works as a
password reset. For a non-admin account, `create-admin` has no flag to pass.
Run the underlying command with Go's `-admin` flag instead, the way the
justfile's own `seed` target does:

```bash
FILEMONK_ADMIN_PASSWORD=... go run ./cmd/server -config config.huml \
  -create-admin teammate@example.com -admin-name "Teammate" -admin=false
```

**Path B** needs nothing extra. The compose `seed` service runs the same
command against the container, creating `admin@example.com` with the
password `devpass123`. That credential is public, since it ships in the
compose file, so it is fine on localhost and wrong anywhere else.

Then sign in at http://localhost:8080.

---

## Seed data

An empty instance proves the server starts and nothing else. Two targets fill
it.

### `just seed`, the browser-test accounts

Creates `alex@example.com` (admin) and `sam@example.com` (regular user), both
with password `devpass123`. These are the accounts the Playwright suite signs
in as. It is safe to re-run. It resets their passwords rather than failing,
which is also why `just dev-docker` and `just test-e2e-frontend` both run it.

### `just seed-dev`, a stack that looks used

`./scripts/seed-dev.sh` against `http://localhost:8080` (pass another base URL
as an argument). It creates:

- ~20 people and three teams: Engineering, Design, and Operations, each with a
  quota, a file-size ceiling, and a retention default.
- Five projects (Platform, Brand, Finance, Company Handbook, Archive 2025)
  with members, nested folders and real files of several types.
- Share links, including a password-protected one, and grants to named users.
- A populated trash and audit log.

Everything goes through the HTTP API, uploads included via TUS, so the
objects, checksums, and audit history are real rather than invented. The
script doubles as a broad smoke test. It tops up rather than duplicates on
re-run, but it never undoes. Anything you deleted comes back on the next run.
For the intended shape, start from nothing.

### `just reseed`, throw it away and start again

```bash
just reseed
```

`docker compose down -v`, rebuild, wait for health, then the full seed-dev.

!!! warning "`reseed` destroys the database and the object store"
    `down -v` deletes the Postgres and SeaweedFS volumes. This is a development
    stack, so that is usually the point, but read the command before running
    it on anything you cared about.

---

## Running the tests

| Target | What it runs | Needs |
|---|---|---|
| `just test-frontend-unit` | `bun test src/js`: pure sorting and filtering logic. | Nothing running. No browser. |
| `just test-backend` | `go test -v ./...`: every Go unit and handler test. | The `db` container. It creates the `filemonk_test` database itself if it does not exist. |
| `just test-e2e-backend` | `go test -v ./internal/e2e/...`: backend end-to-end tests. Creates `filemonk_test` first if needed. | The `db` container. |
| `just test-e2e-frontend` | `bun run test:e2e`: the Playwright suite, signed in as `alex@example.com` and `sam@example.com`. Runs `just seed` first. | A server already running, from `just dev` or `just dev-docker`. |
| `just test` | `test-frontend-unit`, then `test-backend`, then `test-e2e-backend`, in that order. | The `db` container. Does not run `test-e2e-frontend`. |

`test-backend` and `test-e2e-backend` both use `localhost:5432` by default.
Set `TEST_DATABASE_URL` to point them elsewhere. Neither needs SeaweedFS. They
run their storage tests against a local temp directory, not S3.

---

## First-run failure modes

Things that go wrong in ways that look like the app is broken:

**403 `cross-origin request rejected` on every login and upload.**
CSRF protection compares every browser POST's `Origin` against
`server.base_url`. On localhost the sample value is already right. Behind a
proxy it must be the URL browsers actually reach, not the container's internal
address. This looks like a broken app, not a configuration error. See
[Deployment](deployment.md).

**An environment variable that silently does nothing.**
Nested keys use a double underscore per level:
`FILEMONK_DATABASE__URL`, `FILEMONK_AUTH__JWT_SECRET`,
`FILEMONK_STORAGE__S3__BUCKET`. A single underscore names nothing and is
ignored without a message. If a setting appears not to apply, count the
underscores. `/admin/settings` shows where each value came from.

**The server starts, then stops, complaining about the S3 bucket.**
The S3 backend checks that its bucket exists on startup and refuses to run
without it. That is correct behavior, but a poor first run. The compose stack
wires `s3-init`, which creates the bucket, to complete before `api`
starts. That ordering is why the services exist. If you bring services up
selectively on a fresh stack, for example `docker compose up -d api` alone,
the bucket may not be there yet. Bring the stack up as a whole with
`just dev-docker`.

This can also happen on Path A. `just dev` reads `config.huml`, which
defaults to local storage, but Path A and Path B share the same Compose
database. Once anything has seeded an S3 storage location there, for example
an earlier `just dev-docker` run, every later server start checks that
location and connects to it, no matter which backend is configured as
default. `just dev` starts SeaweedFS for exactly this reason. Bring it up
yourself first if you ever run the server without `just dev`, or it can exit
at startup.

**Port collisions on 5432 and 9000.**
Compose publishes the database and SeaweedFS to the host. A local PostgreSQL
or S3 service already holding either port will collide. Stop it, or change
the port mappings.

**The JWT secret error.**
Covered above. The sample value is refused at startup. Generate one.

---

## Where to go next

- [Configuration](configuration.md): every key in `config.huml`, what lives
  in the admin UI instead, and the environment variable mapping.
- [Architecture](architecture.md): the server, the database schema, storage
  backends, and background jobs.
- [Deployment](deployment.md): required before pointing an instance at real
  data. Covers storage first-boot semantics, the encryption key, backups, and
  the rollbacks that lose data.
