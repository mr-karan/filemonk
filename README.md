<a href="https://zerodha.tech"><img src="https://zerodha.tech/static/images/github-badge.svg" align="right" /></a>

# FileMonk

Self-hosted file sharing for teams. Keep files in projects, choose who can view,
upload, or change them, and share them with people outside your team by link.

FileMonk is one Go binary with PostgreSQL and the storage you choose: an
S3-compatible bucket or a local directory.

[Website](https://filemonk.mrkaran.dev/) ·
[Quick start](https://filemonk.mrkaran.dev/getting-started/) ·
[Documentation](https://filemonk.mrkaran.dev/docs/) ·
[Releases](https://github.com/mr-karan/filemonk/releases)

![A FileMonk project with folders and files, a search box, and buttons to add a folder and upload](docs/content/screenshots/03-file-browser.png)

## Features

- **[Share by link](https://filemonk.mrkaran.dev/features/sharing/).** Send a file
  or folder to anyone, with an optional password, expiry, and download limit.
  Collect files with an upload-only link.
- **[Roles and teams](https://filemonk.mrkaran.dev/features/rbac/).** Give a person
  or team a role in a project, or access to a single file or folder. Define your
  own roles.
- **[Resumable uploads](https://filemonk.mrkaran.dev/features/uploads/).** Upload
  files and whole folders. An interrupted upload continues from the last byte the
  server stored.
- **[Versions and trash](https://filemonk.mrkaran.dev/features/versions/).** Restore
  an earlier version of a file, or a file that someone deleted.
- **[Previews](https://filemonk.mrkaran.dev/features/previews/).** Open images,
  video, audio, PDF, Markdown, CSV, JSON, and ZIP files in the browser.
- **[Accounts and single sign-on](https://filemonk.mrkaran.dev/features/authentication/).**
  Invite people, or let them sign up through any OIDC provider from the email
  domains you choose. New sign-ups can wait for an administrator's approval.
- **[Limits and lifetimes](https://filemonk.mrkaran.dev/features/storage/).** Limit
  storage for each person, project, and team, and let files expire after a set
  number of days.
- **Audit log.** See who uploaded, downloaded, shared, or deleted a file, and from
  which address.
- **[REST API](https://filemonk.mrkaran.dev/api/overview/) and
  [WebDAV](https://filemonk.mrkaran.dev/api/webdav/).** Automate with scoped tokens
  and an [OpenAPI description](openapi.yaml), or mount a project as a drive.
- **[AI agents](https://filemonk.mrkaran.dev/guides/agents/).** Connect Claude Code,
  Codex, Cursor, or any MCP client. An agent finds, reads, writes, and shares files
  with the permissions of its token, and the audit log shows what it did.
- **[Backups](https://filemonk.mrkaran.dev/operations/backups/) and
  [monitoring](https://filemonk.mrkaran.dev/operations/monitoring/).** Back up the
  database and files together, test the restore with a drill, and watch the server
  with Prometheus metrics and alert rules.

## Quick start

You need Docker with Compose 2.23.1 or newer, `curl`, `openssl`, and ports 8080 and
9000 free.

```bash
mkdir filemonk && cd filemonk
curl -fsSLO https://github.com/mr-karan/filemonk/releases/latest/download/docker-compose.yml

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

Open `http://localhost:8080` and sign in with that email address and password.

To run it on a server for your team, follow
[Deployment](https://filemonk.mrkaran.dev/deployment/). Each
[release](https://github.com/mr-karan/filemonk/releases/latest) also has binaries
for Linux and macOS.

## Development

You need Go 1.26 or newer, [bun](https://bun.sh),
[just](https://github.com/casey/just), and Docker.

```bash
cp config.sample.huml config.huml
# Set auth.jwt_secret to the output of: openssl rand -base64 48
just dev                                                                      # terminal 1
FILEMONK_ADMIN_PASSWORD=change-this-password just create-admin you@example.com  # terminal 2
```

[Development](https://filemonk.mrkaran.dev/development/) covers sample data, tests,
and running everything in Docker. Read [CONTRIBUTING.md](CONTRIBUTING.md) before you
send a change.

## Security

Report a vulnerability through [SECURITY.md](SECURITY.md) and not in a public issue.

## Licence

[AGPL-3.0](LICENSE)
