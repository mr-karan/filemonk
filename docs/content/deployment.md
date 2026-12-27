---
title: Deployment
description: >-
  Run FileMonk on a server: public addresses, a reverse proxy with HTTPS, the
  choices the first start makes permanent, encryption keys, and replicas.
---

# Deployment

This page takes the stack from the [quick start](getting-started.md) to a server
that other people use. It also lists the choices that are hard to change later.

!!! warning "Decide these before the first start"
    - **The storage backend and bucket.** The first start copies them into the
      database. FileMonk cannot move files to another bucket or directory
      afterwards.
    - **The encryption key.** Keep it with your other secrets, apart from the
      database backups.
    - **The public address of the object store**, if browsers download from it
      directly.

Do not deploy the `docker-compose.yml` in the root of the repository. It is the
development stack, and its passwords and keys are public. Use the Compose file
attached to each [release](https://github.com/mr-karan/filemonk/releases/latest).

## Required settings

The server refuses to start without these three.

| Setting | Environment variable | Value |
|---|---|---|
| `database.url` | `FILEMONK_DATABASE__URL` | One PostgreSQL URL. PostgreSQL 16 or newer. |
| `auth.jwt_secret` | `FILEMONK_AUTH__JWT_SECRET` | At least 32 random characters, for example from `openssl rand -hex 32`. |
| `server.base_url` | `FILEMONK_SERVER__BASE_URL` | The exact address people type into the browser. |

Two underscores separate the levels of a setting. The server also stops when it
finds a `FILEMONK_*` variable it does not know, so a misspelt name cannot be
ignored. [Configuration](configuration.md) lists all of them.

The release Compose file uses shorter names in `.env`, such as
`FILEMONK_JWT_SECRET` and `FILEMONK_BASE_URL`, and passes them to the container
under the names above. To set anything else, add it under `environment` in a
`docker-compose.override.yml`.

## Put a reverse proxy in front

FileMonk serves plain HTTP. The release Compose file listens on `127.0.0.1`
only, so nothing is reachable from outside until you add a proxy with HTTPS.

This Caddyfile serves FileMonk and the bundled object store, and obtains the
certificates:

```text
files.example.com {
	reverse_proxy 127.0.0.1:8080
}

s3.files.example.com {
	reverse_proxy 127.0.0.1:9000
}
```

Then set both addresses in `.env` and start the stack:

```bash
FILEMONK_BASE_URL=https://files.example.com
FILEMONK_S3_PUBLIC_ENDPOINT=https://s3.files.example.com
```

With another proxy, check three things:

- It allows large request bodies and does not hold a whole upload before passing
  it on. In nginx, set `client_max_body_size 0` and `proxy_request_buffering off`.
- It passes the `Host` header unchanged to the object store. Download addresses
  are signed for that host name.
- It allows the WebDAV methods if people mount projects. See
  [WebDAV](api/webdav.md).

### The base URL must match the browser

FileMonk compares every sign-in and upload with `server.base_url` to block
requests from other sites. If the address is wrong, sign-in and uploads fail with
`403 cross-origin request rejected`.

### The object store needs a public address too

Most downloads redirect the browser to the object store with an address that
works for two minutes. The browser must therefore reach the store at its public
address, not only at the address FileMonk uses inside Docker.

`FILEMONK_S3_PUBLIC_ENDPOINT` sets that address **on the first start only**. If
the stack has already run, change it under **Administration > Settings >
Storage**, in **Public endpoint**. The change applies within five seconds.

Local storage needs none of this. FileMonk sends those files itself.

### Record the real client address

Without `server.trusted_proxies`, FileMonk sees the proxy as the client of every
request. The audit log then shows the proxy's address, and all users share one
sign-in limit. Name the address that the proxy connects from.

With the release Compose file and a proxy on the same host, that is the gateway
of the Docker network. Find it with:

```bash
docker network inspect filemonk_default --format '{{(index .IPAM.Config 0).Gateway}}'
```

Put it in `docker-compose.override.yml` and run `docker compose up -d`:

```yaml
services:
  api:
    environment:
      FILEMONK_SERVER__TRUSTED_PROXIES: 172.18.0.1/32
```

### Several hostnames

One instance can answer on more than one hostname. List the others in
`server.additional_base_urls`:

```huml
server::
  base_url: "https://files.example.com"
  additional_base_urls::
    - "https://files.example.net"
```

- Every entry must use the same scheme as `server.base_url`.
- People sign in on each hostname separately. A session on one does not carry
  over to another.
- Register `https://<hostname>/api/v1/auth/callback/<name>` with each identity
  provider for every hostname.
- Emails, invitations, and share links always use `server.base_url`.
- The proxy must pass the original `Host` header. A hostname that is not listed
  is treated as `server.base_url`, so browser sign-in on it fails.
- If the storage bucket has CORS rules, allow every hostname.

## Storage choices the first start fixes

FileMonk keeps files in an S3-compatible bucket or in a local directory. One
backend serves the whole instance. The first start copies the `storage` settings
into the database. After that, the database wins and the file or environment
variables are ignored.

Once a location holds files, you can still change its name, region, public
endpoint, and credentials. You cannot change its bucket, endpoint, directory, or
addressing style, because that would strand the files.
[Storage and retention](features/storage.md) covers both backends.

Set `FILEMONK_STORAGE__LOCAL__ROOT_DIR` to a writable path even if you use S3.
FileMonk records a local location either way.

## The encryption key

`settings.encryption_key` encrypts the storage credentials and the mail password
that an administrator enters in the web interface, and the signing secrets of
webhooks. Credentials from the configuration or from an instance role do not use
it. Generate it with `openssl rand -base64 32`.

- Back it up apart from the database. Someone who has both can read the stored
  credentials.
- If you lose it while a storage location uses stored credentials, the server
  will not start. To recover, set that location's `credential_mode` to `external`
  in the database, delete its row in `storage_credentials`, and supply the
  credentials through configuration.
- To replace it, move the old value to `settings.previous_encryption_key`, put
  the new value in `settings.encryption_key`, and restart. FileMonk encrypts the
  stored values again at startup. Remove the old key at the next restart.

## Accounts

Administrators invite people under **Administration > Users**. With single sign-on
you can also let people from chosen email domains
[sign up](features/authentication.md#sign-up), and approve each account first.

Set up a mail server to send invitations and password resets. Without one, copy
the invitation link and send it yourself, and use the
[command-line reset](features/authentication.md#password-recovery-without-smtp)
for a forgotten password.

## Email notifications

Connect a relay under **Administration > Settings > Mail**. Each message names
your FileMonk site and explains why it reached you.

### Account and security

These emails stay on while the relay is configured.

| When | Who gets the email |
| --- | --- |
| An administrator invites someone or renews an invitation | The invited person gets a link to choose a password. |
| Someone requests a password reset | The account owner gets a single-use link. |
| A password changes, including after a reset | The account owner gets the time of the change and recovery steps. |
| A sign-up needs approval | Active instance administrators get a link to the pending list. |
| An administrator approves a sign-up | The new member gets a link to sign in. |
| An administrator sends a relay test | The administrator selected on the Mail page gets the test. |

### Optional emails

These start on. To turn them off, open **Account** and clear **Email me
about projects, shares and storage**. The link at the bottom of each optional
email takes you there. The same page lists the folders you watch, each with **Stop
watching**.

| When | Who gets the email |
| --- | --- |
| Someone adds a person to a project | The new member sees who added them and their role. |
| Someone shares a file or folder directly with a person | That person gets a link to the shared item or their shared files. |
| Files arrive through a file drop | The link creator gets a count and up to ten file names after ten quiet minutes, at most once per hour per link. |
| Files arrive in a [watched folder](features/uploads.md#watch-a-folder) | Each person who watches it, and can still open it, gets a count and up to ten file names per folder. The email waits for ten quiet minutes, or an hour if files keep coming, and goes out at most once per hour per project. |
| An access token has seven days or less left | The owner gets one reminder per token. For service accounts, active instance administrators get the reminder. Tokens made to last two weeks or less send none. |
| A project reaches 90% of its storage limit | Project administrators get one warning. Another warning can follow once usage drops below 80% and reaches 90% again. |

### Keep email out of spam

Use a sender people associate with your site, such as `files@example.com`
for `files.example.com`. Authorize your relay with SPF, enable DKIM signing
and publish a DMARC policy for the sender domain. Select **Send test** on
the Mail page. In your inbox, open **Show original** and check the SPF,
DKIM and DMARC results.

## More than one replica

Replicas share the database, the JWT secret, the encryption key, and the storage.
Local storage works across replicas only on a shared filesystem that is mounted
at the same path. The server cannot tell at startup that a disk is not shared.
Uploads then land on one replica and fail to download from the others, and the
[`FilemonkFilesWithoutObjects` alert](operations/monitoring.md#alerts) fires.

1. Run `filemonk-server -migrate` once, and leave `database.auto_migrate` off.
2. On a new database, start one replica first. It records the storage locations.
3. Start the others.

Settings changes reach every replica within five seconds. Background jobs run on
one replica at a time. Sign-in, password, and file-drop limits are counted in
each replica's memory, so a limit that covers all of them belongs in the proxy.

## Before you invite people

- [ ] Sign in, upload, download, and open a share link through the public
      address.
- [ ] Check that the audit log shows your own address and not the proxy's.
- [ ] Schedule [backups](operations/backups.md), and restore one.
- [ ] Save `.env` or your configuration, with the encryption key, apart from the
      backups.
- [ ] Load the [alert rules](operations/monitoring.md#alerts).
- [ ] Restrict `/metrics` at the proxy, or move it to
      [its own listener](operations/monitoring.md#metrics).

If the object store is down when the server starts, the server exits. The
release Compose file restarts it until the store answers. Do the same under
systemd with `Restart=on-failure`.
