# === Development ===

# Reset everything - removes database volumes and local data
reset:
    docker compose down -v
    rm -rf data/files/*
    @echo "Reset complete. Run 'just setup' to reinitialize."

# Start all (db + server + asset watcher)
#
# The frontend is server-rendered, so there is no separate dev server: the Go
# process serves the pages. Templates re-parse per request and the watcher
# rebuilds CSS/JS on save, so only Go changes need a restart.
dev:
    docker compose up -d db minio minio-init
    @echo "Waiting for database and object store..."
    @sleep 2
    just dev-assets & assets_pid=$!; trap "kill $assets_pid 2>/dev/null; exit 0" INT TERM; just dev-backend; kill $assets_pid 2>/dev/null; exit 0

# Start the server only (assumes assets are already built)
dev-backend:
    go run ./cmd/server -config config.huml

# Rebuild frontend assets on change
dev-assets:
    cd ui && bun install && bun run watch

# Build frontend assets once
build-assets:
    cd ui && bun install && bun run build

# === Build ===

# Build backend server
build-backend:
    go build -o bin/server ./cmd/server

# Build CLI
build-cli:
    go build -o bin/filemonk ./cmd/filemonk

# Build frontend assets
build-frontend:
    cd ui && bun run build

# Build production binary with the frontend compiled in.
# The `embed` tag switches ui/ from reading the working tree to the embedded
# copy, so ui/dist must exist before the Go build runs.
build-prod:
    cd ui && bun install && bun run build
    go build -tags embed -ldflags="-w -s" -o bin/filemonk-server ./cmd/server

# === Test ===

# Pure frontend logic (table sorting and filtering). No browser needed, so it
# runs in the same second as the Go unit tests rather than with the e2e suite.
test-frontend-unit:
    cd ui && bun test src/js

# Run backend tests
test-backend:
    go test -v ./...

# Run backend E2E tests (requires test database)
test-e2e-backend:
    @docker compose exec -T db psql -U filemonk -d filemonk -c "CREATE DATABASE filemonk_test;" 2>/dev/null || true
    go test -v ./internal/e2e/... -count=1

# Run frontend E2E tests (requires a running server — see `just dev`).
#
# Seeds first: the suite signs in as fixed accounts, and a stack brought up on
# empty volumes has only the administrator the compose seed creates. Without
# this the whole suite fails at the login form, which looks like the app is
# broken rather than like a missing fixture.
test-e2e-frontend: seed
    cd ui && bun install && bun run test:e2e

# Run frontend E2E tests with the Playwright UI
test-e2e-frontend-ui:
    cd ui && bun install && bun run test:e2e:ui

# Run all tests
test: test-frontend-unit test-backend test-e2e-backend

# === Lint/Format ===

# Run backend linter
lint-backend:
    golangci-lint run ./...

# Lint all
lint: lint-backend

# Format all
fmt:
    go fmt ./...

# === Database ===

# Start database
# Regenerate the sqlc query layer. The sqlc version is pinned as a Go tool
# dependency in go.mod, so this produces the same output on every machine —
# before it was pinned, regenerating on a newer sqlc silently changed column
# nullability on unrelated queries.
sqlc:
    go tool -modfile=tools/go.mod sqlc generate
    go build ./...

# Fails if the committed generated code does not match the queries. Run in CI:
# generated code that has drifted from its source is worse than none, because
# it looks authoritative.
#
# The output directory is cleared first. sqlc rewrites the files it generates
# but never removes ones whose query file has gone, so `git diff` alone reports
# clean while a stale generated file sits there compiling after its source
# query has been deleted.
sqlc-check:
    rm -rf internal/database/sqlc
    go tool -modfile=tools/go.mod sqlc generate
    @if git status --porcelain -- internal/database/sqlc | grep .; then \
        echo "generated code is out of date; run 'just sqlc'"; exit 1; \
    fi
    go build ./...

# Create the first administrator. Required on a fresh install: there is no
# registration endpoint, and every user-creation API needs an admin to call it,
# so without this the only way in is hand-writing a bcrypt hash into SQL.
#
#   FILEMONK_ADMIN_PASSWORD=... just create-admin you@example.com
create-admin email name="":
    @test -n "$FILEMONK_ADMIN_PASSWORD" || (echo "set FILEMONK_ADMIN_PASSWORD" && exit 1)
    go run ./cmd/server -config config.huml -create-admin {{email}} -admin-name "{{name}}"

# Seed the accounts the browser tests sign in as. Safe to re-run; it resets
# their passwords rather than failing.
seed:
    FILEMONK_ADMIN_PASSWORD=devpass123 go run ./cmd/server -config config.huml -create-admin alex@example.com -admin-name "Alex Morgan"
    FILEMONK_ADMIN_PASSWORD=devpass123 go run ./cmd/server -config config.huml -create-admin sam@example.com -admin-name "Sam Carter" -admin=false

# Fill a running dev stack with data that looks like a team using it: ~20
# people, three teams with limits, five projects, nested folders, files of
# several types, share links, grants and a populated trash and audit log.
#
# Everything goes through the HTTP API, so the objects, checksums and audit
# history are real rather than invented — which also means this doubles as a
# broad smoke test.
seed-dev:
    ./scripts/seed-dev.sh

# Throw the dev stack away and rebuild it with the full seed. Destroys the
# database and the object store; the drill guard does not apply here, so read
# the command before running it.
reseed:
    docker compose down -v
    docker compose up -d --build
    @until curl -sf -o /dev/null http://localhost:8080/health; do sleep 2; done
    ./scripts/seed-dev.sh

# Bring up the whole stack in Docker — postgres, MinIO with its bucket, and
# the server on S3 — then seed the browser-test accounts. This is the path that
# should work from a clean checkout.
dev-docker:
    docker compose up -d
    just seed

# Back up both halves of the state: the database and the objects. Pass a
# destination directory.
#
#   just backup /srv/backups/filemonk-$(date +%F)
backup dest:
    ./scripts/backup.sh {{dest}}

# Prove the backup can be restored, and measure what it costs.
#
# Runs the whole loop against a throwaway stack on shifted ports, so it does
# not disturb a running instance — a drill that requires an outage is a drill
# that gets skipped. DESTRUCTIVE to the drill project only; it refuses to touch
# anything else.
restore-drill:
    COMPOSE_PROJECT_NAME=filemonk-drill ./scripts/restore-drill.sh

# Remove the drill's containers and volumes.
restore-drill-clean:
    COMPOSE_PROJECT_NAME=filemonk-drill COMPOSE_FILE=docker-compose.yml:docker-compose.drill.yml docker compose down -v

db-up:
    docker compose up -d db

# Reset database (drop and recreate)
db-reset:
    docker compose down -v
    docker compose up -d db

# Open database shell
db-shell:
    docker compose exec db psql -U filemonk -d filemonk

# === Documentation ===
#
# Zensical site. The config must be passed explicitly: auto-discovery looks
# for mkdocs.yml, not zensical.yml.
docs-dev:
    cd docs && uv run zensical serve -f zensical.yml

# Build the documentation site
docs-build:
    cd docs && uv run zensical build -f zensical.yml

# === Release ===
#
# Builds the container image and pushes it to a registry. These targets are for
# whoever deploys this; nothing here is required to develop or run FileMonk.
#
# Point them at your own registry with environment variables. There are no
# defaults for the registry on purpose, so a stray `just release` cannot push
# somewhere unintended:
#
#   FILEMONK_REGISTRY   e.g. 123456789012.dkr.ecr.eu-west-1.amazonaws.com
#   FILEMONK_IMAGE      repository name within the registry
#   AWS_PROFILE         only used by the ECR helper targets
#   AWS_REGION          only used by the ECR helper targets
#
# The image builds linux/amd64 regardless of the host architecture, because
# that is what the deployment targets run. buildx is here for that, not to
# publish a multi-arch manifest nobody consumes.

registry := env_var_or_default("FILEMONK_REGISTRY", "")
image := env_var_or_default("FILEMONK_IMAGE", "filemonk")
aws_profile := env_var_or_default("AWS_PROFILE", "default")
aws_region := env_var_or_default("AWS_REGION", "")

# Version tag for the image. Derived from git so a tag always names a commit
# you can go back to; -dirty means the tree had uncommitted changes and the
# image cannot be reproduced from the repository alone.
version := `git describe --tags --always --dirty 2>/dev/null || echo dev`

# Log the local docker daemon into ECR. Only needed if your registry is ECR.
ecr-login:
    aws ecr get-login-password --profile {{aws_profile}} --region {{aws_region}} \
      | docker login --username AWS --password-stdin {{registry}}

# Build and push the image. Prints the tag that names the pushed image.
release:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ -z "{{registry}}" ]]; then
      echo "FILEMONK_REGISTRY is not set: refusing to guess where to push." >&2
      echo "  FILEMONK_REGISTRY=my.registry.example just release" >&2
      exit 1
    fi
    if [[ "{{version}}" == *-dirty ]]; then
      echo "refusing to push {{version}}: commit or stash first, or the tag names" >&2
      echo "an image that cannot be rebuilt from this repository." >&2
      exit 1
    fi
    docker buildx build \
      --platform linux/amd64 \
      --build-arg "VERSION={{version}}" \
      --tag "{{registry}}/{{image}}:{{version}}" \
      --push \
      .
    echo
    echo "pushed {{registry}}/{{image}}:{{version}}"

# Build for amd64 without pushing, to check the image actually builds.
release-check:
    docker buildx build --platform linux/amd64 --build-arg VERSION={{version}} --tag filemonk:{{version}} --load .
    docker run --rm filemonk:{{version}} -version || true

# Create the ECR repository. One-off, and only if you deploy from ECR.
ecr-create:
    aws ecr create-repository \
      --profile {{aws_profile}} --region {{aws_region}} \
      --repository-name {{image}} \
      --image-scanning-configuration scanOnPush=true \
      --image-tag-mutability IMMUTABLE
