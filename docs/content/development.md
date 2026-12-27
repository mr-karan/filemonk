---
title: Development
description: >-
  Set up a FileMonk source checkout with just, Docker, Go, and bun, load sample
  data, and run the Go and Playwright tests.
---

# Development

This page sets up a source checkout. Read
[CONTRIBUTING.md](https://github.com/mr-karan/filemonk/blob/main/CONTRIBUTING.md)
first if you plan to send a change. It covers what the project accepts and how to
test single sign-on on your machine.

## Tools

| Tool | Needed for |
|---|---|
| [Docker](https://docs.docker.com/get-docker/) | PostgreSQL and SeaweedFS, or the whole stack |
| [just](https://github.com/casey/just) | Every command on this page. `just --list` shows them all. |
| [Go](https://go.dev/dl/) 1.26 or newer | The server and its tests |
| [bun](https://bun.sh) | CSS and JavaScript in `ui/`, and the browser tests |

To run the stack without changing code, you need only Docker and `just`. See
[run everything in Docker](#run-everything-in-docker).

## Run the server from source

```bash
git clone https://github.com/mr-karan/filemonk.git
cd filemonk
cp config.sample.huml config.huml
```

Set `auth.jwt_secret` in `config.huml` to the output of `openssl rand -base64 48`.
The server refuses the value in the sample, because it is public. Then run:

```bash
just dev
```

This starts PostgreSQL and SeaweedFS in Docker, watches `ui/` for changes, and
runs the server on `http://localhost:8080`. Files go to `data/storage`. Template,
CSS, and JavaScript changes appear when you reload the page. Restart `just dev`
after you change Go code.

Create an administrator in a second terminal:

```bash
FILEMONK_ADMIN_PASSWORD=change-this-password just create-admin you@example.com "Your Name"
```

To run the parts separately, use `just dev-assets` for the asset watcher and
`just dev-backend` for the server. A fresh checkout needs `just build-assets`
before `just dev-backend`.

## Run everything in Docker

```bash
just dev-docker
```

This builds the server image and runs it against SeaweedFS, so use it to work on
S3 behaviour. It creates three accounts, all with the password `devpass123`:

| Account | Role |
|---|---|
| `admin@example.com` | Instance administrator |
| `alex@example.com` | Instance administrator, used by the browser tests |
| `sam@example.com` | Regular user with no projects, used by the browser tests |

These passwords are public. Keep this stack on your own machine. After you change
code, run `docker compose build` and start it again.

## Sample data

`just seed` creates `alex@example.com` and `sam@example.com`, or resets their
passwords.

`just seed-dev` fills a running server with about 20 people, three teams, five
projects, nested folders, share links, and a trash and audit log with entries. It
uses the HTTP API, so the files are real. You can run it again to add what is
missing.

!!! warning "`just reseed` deletes the development database and files"
    It removes the Docker volumes, rebuilds the stack, and runs `seed-dev`.

## Tests

`just check` is the gate before a commit. It runs the linters, checks the
generated database code, and runs the frontend unit tests and the Go tests. Start
the database with `just db-up` first.

| Command | Runs | Needs |
|---|---|---|
| `just check` | Everything a commit needs | The database |
| `just test-frontend-unit` | JavaScript unit tests | Nothing |
| `just test-backend` | All Go tests | The database |
| `just test-e2e-backend` | The Go end-to-end tests only | The database |
| `just test-e2e-frontend` | The Playwright browser tests, on servers it starts itself | The database |

The Go tests use the PostgreSQL server on `localhost:5432`. They create and keep
the databases `filemonk_test_1`, `filemonk_test_2` and so on, one for each test
that runs at the same time. Set `TEST_DATABASE_URL` to use another server or name.
Without a database, the end-to-end tests fail and other database tests are skipped.
`just test-backend` lists the skipped tests at the end. On CI, none are skipped for
that reason.

The tests of the S3 backend skip unless `TEST_S3_ENDPOINT` is set. CI always runs
them. To run them against the SeaweedFS from `docker-compose.yml`:

```bash
docker compose run --rm s3-init
TEST_S3_ENDPOINT=http://127.0.0.1:9000 go test ./internal/storage
```

## Build a release binary

`just build-prod` builds `bin/filemonk-server` with the templates and assets
inside it. A plain `go build` reads `ui/` from the disk at run time.

## Work on this site

The pages are in `docs/content`. You need [uv](https://docs.astral.sh/uv/).

```bash
just docs-dev      # serve the site and rebuild on save
just docs-check    # build it as CI does, then check links and metadata
```

Give each page a `title` and a `description` in its front matter. The check fails
without them, and when an internal link does not resolve.

## Problems

**The server stops with an error about the S3 bucket.** An earlier
`just dev-docker` recorded an S3 location in the shared development database.
Every later start connects to it, even with `default_backend: "local"`. Use
`just dev`, which also starts SeaweedFS.

**Port 5432, 8080, or 9000 is in use.** Stop the other program, or change the
port in `docker-compose.yml`.
