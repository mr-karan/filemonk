# A storage.local.root_dir other than the one in config.sample.huml is left alone.
# Reset everything: remove the Docker volumes and the files in data/storage
reset:
    docker compose down -v
    rm -rf data/storage
    @echo "Reset complete. Run 'just dev' or 'just dev-docker' to start again."

# Templates reload per request. Only Go changes need a server restart.
# Start the database, object store, server and asset watcher.
dev:
    docker compose up -d --wait db seaweedfs
    docker compose run --rm --no-deps -T s3-init
    just dev-assets & assets_pid=$!; trap "kill $assets_pid 2>/dev/null; exit 0" INT TERM; just dev-backend; kill $assets_pid 2>/dev/null; exit 0

# Start Dex, a local OIDC provider for testing SSO sign-in. See "Testing SSO
# locally" in CONTRIBUTING.md for the config.huml block that points at it.
dex:
    docker compose --profile oidc up -d dex

# Start the server only (assumes assets are already built)
dev-backend:
    go run ./cmd/server -config config.huml

# Rebuild frontend assets on change
dev-assets:
    cd ui && bun install && bun run watch

# Build frontend assets once
build-assets:
    cd ui && bun install && bun run build

# Build backend server
build-backend:
    go build -o bin/server ./cmd/server

# Build frontend assets
build-frontend:
    cd ui && bun run build

# Build production binary with the frontend compiled in.
# The `embed` tag switches ui/ from reading the working tree to the embedded
# copy, so ui/dist must exist before the Go build runs.
build-prod:
    cd ui && bun install && bun run build
    go build -tags embed -ldflags="-w -s" -o bin/filemonk-server ./cmd/server

# Run frontend unit tests without a browser or server.
test-frontend-unit:
    cd ui && bun install && bun test src/js

# A skipped test does not fail the run, so the skipped ones are listed at the end.
# Run backend tests
test-backend:
    #!/usr/bin/env bash
    set -uo pipefail
    log="$(mktemp)"
    trap 'rm -f "$log"' EXIT
    go test -v ./... | tee "$log"
    status=$?
    if skipped="$(grep -e '--- SKIP' "$log")"; then
      printf '\nThese tests were skipped:\n%s\n' "$skipped"
    fi
    exit "$status"

# Run backend E2E tests (requires test database)
test-e2e-backend:
    go test -v ./internal/e2e/... -count=1

# Starts its own servers and databases, so only the database from `just db-up`
# must be running. Takes Playwright arguments: e2e/files.spec.ts -g "move"
# Run frontend E2E tests
[positional-arguments]
test-e2e-frontend *args:
    @cd ui && bun tools/e2e.mjs "$@"

# Run frontend E2E tests with the Playwright UI, against a running server
test-e2e-frontend-ui: seed
    cd ui && bun install && bun run test:e2e:ui

# test-backend already runs internal/e2e, so test-e2e-backend is not repeated in
# the two recipes below.
# Run every test but the browser suite
test: test-frontend-unit test-backend

# The Go tests need the database from `just db-up`.
# The gate before a commit: lint, generated code and every test but the browser suite
check: lint sqlc-check test-frontend-unit test-backend

# .golangci.yml also enables the gofmt and import-order formatters, so
# unformatted code fails here.
# Run backend linter
lint-backend:
    golangci-lint run ./...

# Lint all
lint: lint-backend

# Apply the formatters that `just lint` checks
fmt:
    golangci-lint fmt ./...

# Regenerate the query layer using the sqlc version pinned in tools/go.mod.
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

# Bootstrap the first administrator on a fresh install. Account creation
# otherwise requires an existing administrator.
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

# Start PostgreSQL, SeaweedFS, and FileMonk in Docker, then seed the
# browser-test accounts. Needs only Docker and just: the seed runs inside the
# server image, not through Go on the host.
dev-docker:
    docker compose up -d --wait api
    docker compose run --rm --no-deps -T -e FILEMONK_ADMIN_PASSWORD=devpass123 api -create-admin alex@example.com -admin-name "Alex Morgan"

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

# Zensical site. The config must be passed explicitly: auto-discovery looks
# for mkdocs.yml, not zensical.yml.
docs-dev:
    cd docs && uv run zensical serve -f zensical.yml

# Build the documentation site
docs-build:
    cd docs && uv run --locked zensical build --strict -f zensical.yml

# Build the site, then check its links, metadata and images. CI runs this for
# pull requests and for the site it publishes.
docs-check: docs-build
    cd docs && uv run --locked python check_site.py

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

# Render sample email as HTML and plain text without an SMTP relay.
mail-preview dir:
    MAIL_PREVIEW_DIR=$(realpath -m {{quote(dir)}}) go test ./internal/service -run '^TestMailPreview$' -count=1
