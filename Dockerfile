# ── Frontend assets ───────────────────────────────────────────────────────
# Built first and separately so a Go-only change doesn't re-run bun install.
FROM --platform=$BUILDPLATFORM oven/bun:1-alpine AS assets

WORKDIR /ui

COPY ui/package.json ui/bun.lock ./
RUN bun install --frozen-lockfile

COPY ui/build.mjs ./
COPY ui/src ./src
RUN bun run build

# ── Go build ──────────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine AS builder

RUN apk add --no-cache git ca-certificates

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# ui/dist is gitignored and so is absent from the build context; bring in the
# assets stage's output before compiling.
COPY --from=assets /ui/dist ./ui/dist

# The `embed` tag compiles the templates and assets into the binary. The image
# tag is also compiled into startup logs; without the build argument every
# production allocation reports the useless default version "dev".
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -tags embed \
    -ldflags="-w -s -X main.version=${VERSION}" -o /filemonk ./cmd/server

# Certificates, timezone data, and account records are architecture-independent.
FROM --platform=$BUILDPLATFORM alpine:3.23 AS runtime-files
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -u 1000 filemonk && \
    mkdir -p /var/lib/filemonk/files

# ── Runtime ───────────────────────────────────────────────────────────────
FROM alpine:3.23

WORKDIR /app

COPY --from=builder /filemonk /app/filemonk
COPY --from=runtime-files /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=runtime-files /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=runtime-files /etc/passwd /etc/group /etc/
COPY --from=runtime-files --chown=1000:1000 /var/lib/filemonk /var/lib/filemonk

# The image's writable directory, so the local backend has somewhere to go
# without being told. The default is relative ("data/storage"), which resolves
# under WORKDIR — and /app belongs to root while the process does not, so a
# deployment that never configured this used to fail on a directory it may not
# even use. First boot freezes this value into storage_locations, so getting it
# right before the first start matters more than it looks.
ENV FILEMONK_STORAGE__LOCAL__ROOT_DIR=/var/lib/filemonk/files

USER filemonk

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:8080/health/ready || exit 1

ENTRYPOINT ["/app/filemonk"]
