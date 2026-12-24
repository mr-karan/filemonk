---
title: Quick start
description: >-
  Run FileMonk on your machine with Docker Compose, create the first
  administrator, upload a file, and share it by link.
---

# Quick start

This guide runs FileMonk on your own machine with Docker Compose. At the end you
have a running server, an administrator account, and a shared folder.

To run FileMonk for other people, finish this guide and then read
[Deployment](deployment.md). To work on the code, go to
[Development](development.md).

## Before you start

You need:

- Docker with Compose 2.23.1 or newer. Check with `docker compose version`.
- `curl` and `openssl`.
- Ports 8080 and 9000 free on your machine.

The stack runs FileMonk, PostgreSQL 17, and SeaweedFS, an S3-compatible object
store. The images support `linux/amd64` and `linux/arm64`.

## 1. Download the Compose file and generate secrets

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
```

Keep `.env`. The database and the object store are created with these values, so
a new file will not open the old data.

## 2. Create your account

Change the email address and the password, then run:

```bash
FILEMONK_ADMIN_PASSWORD=change-this-password \
  docker compose run --rm -e FILEMONK_ADMIN_PASSWORD api -create-admin you@example.com
```

Compose starts the database, applies the migrations, and creates an
administrator. Run the same command again if you forget the password. It updates
the existing account.

## 3. Start the server

```bash
docker compose up -d --wait
```

Open [http://localhost:8080](http://localhost:8080) and sign in.

## 4. Upload and share

1. Select **New project** and give it a name.
2. Drop files or a folder onto the listing, or select **Upload**.
3. Open the menu on a row and select **Share**.
4. On the **Links** tab, set an expiry or a password if you want one, and select
   **Create link**.
5. Open the link in a private window to see what the other person sees.

![A project's file listing, with a search box above the list, buttons to add a folder and upload, and a menu for members, settings, the audit log, and trash](screenshots/03-file-browser.png){ width="1760" height="1180" }

Links use the address in `FILEMONK_BASE_URL`, which is `http://localhost:8080`
for now. They work for other people once you follow [Deployment](deployment.md).

## Give each person a private space

FileMonk can give each person a workspace that only they can browse. Go to
**Administration > Settings > Files** and turn on **Enable My files**. A
workspace is created when someone first opens **My files** in the sidebar. They
can share single files and folders from it.
[Roles and teams](features/rbac.md#personal-workspaces) explains what
administrators can and cannot see.

## Stop or remove it

```bash
docker compose down       # stop, and keep the data
docker compose down -v    # stop, and delete every file and account
```

## When something fails

**`openssl: command not found`.** Install OpenSSL, delete `.env`, and repeat
step 1. Without it, `.env` has empty secrets and Compose refuses to start.

**`port is already allocated`.** Another program uses port 8080 or 9000. Stop it,
or change the first number of the port mapping in `docker-compose.yml`. If you
move port 8080, set `FILEMONK_BASE_URL` in `.env` to the new address. If you move
port 9000, set `FILEMONK_S3_PUBLIC_ENDPOINT` before the first start.

**Sign-in or upload fails with `cross-origin request rejected`.** The address in
your browser differs from `FILEMONK_BASE_URL`. `http://127.0.0.1:8080` and
`http://localhost:8080` count as different addresses.

**Downloads fail, and the browser tries to open `localhost:9000`.** Downloads go
from the object store to your browser, so the browser must reach it. See
[the object store address](deployment.md#the-object-store-needs-a-public-address-too).

**The server exits.** Run `docker compose logs api migrate`. FileMonk names the
setting it refused. An unknown `FILEMONK_*` variable also stops it, because a
misspelt setting would otherwise be ignored.

## Without Docker

Each [release](https://github.com/mr-karan/filemonk/releases/latest) has
`filemonk-server` archives for Linux and macOS (`amd64` and `arm64`) and a
`checksums.txt`. You supply PostgreSQL 16 or newer and storage. This starts a
server that keeps files in a directory:

```bash
export FILEMONK_DATABASE__URL='postgres://filemonk:PASSWORD@localhost:5432/filemonk?sslmode=disable'
export FILEMONK_AUTH__JWT_SECRET="$(openssl rand -hex 32)"
export FILEMONK_SERVER__BASE_URL=http://localhost:8080
export FILEMONK_STORAGE__DEFAULT_BACKEND=local
export FILEMONK_STORAGE__LOCAL__ROOT_DIR="$PWD/files"

./filemonk-server -migrate
FILEMONK_ADMIN_PASSWORD=change-this-password ./filemonk-server -create-admin you@example.com
./filemonk-server
```

Store the JWT secret somewhere permanent before you rely on this. A new secret
signs everyone out. [Configuration](configuration.md) covers the other settings.
