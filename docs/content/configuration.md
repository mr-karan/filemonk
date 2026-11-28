---
title: Configuration
---

# Configuration

FileMonk is configured in three tiers. Knowing which tier a setting belongs
to answers most configuration questions.

| Tier | Examples | Lives in | Edited |
|---|---|---|---|
| **Bootstrap** | `database.url`, `auth.jwt_secret`, listen address, `settings.encryption_key` | HUML file / environment only | by redeploying |
| **Infrastructure** | storage locations and their credentials, OIDC providers | `storage_locations` and friends in the database | admin UI, with constraints |
| **Policy** | upload limits, share rules, retention, TTL defaults | `settings` row in the database | admin UI, freely |

Bootstrap values cannot move into the database for structural reasons: the
database URL cannot be read from the database, and the JWT secret gates the
session of the administrator who would edit it. Infrastructure and policy
settings are the ones an administrator changes at runtime.

This page covers the bootstrap tier. The other two live under
Administration → Settings in the web UI.

## Runtime upload type policy

Administration → Settings → Files can restrict new files to a list of filename
extensions. `allowed_file_extensions` is empty by default, which means uploads
remain unrestricted. When the list is active, the server matches complete,
case-insensitive suffixes only. `.tar.gz` matches `backup.tar.gz`, and `.sh`
does not match `script.sh.txt`. This is not MIME validation, content inspection, or
malware scanning.

Extensions are normalised to lowercase dotted values, deduplicated, and sorted.
The policy accepts up to 100 entries, each up to 32 bytes. The server refuses
paths, whitespace, wildcards, and dot-only values. Files without a dot are
rejected while the list is active, unless `allow_extensionless_files` is
enabled. Dotfiles remain ordinary suffix matches, so `.env` needs an explicit
`.env` entry.

The server applies the rule immediately to TUS creation and chunks,
authenticated and public shared uploads, WebDAV `PUT`/`COPY`, and filenames
introduced by rename or move. Existing files are unaffected: they can still be
read, downloaded, deleted, or moved without changing their name. An API
rejection is `415` with the `file_type_not_allowed` code and the active
policy, so integrations should treat the server as authoritative.

## Other upload settings on the same page

Two more upload settings live on Administration → Settings → Files,
alongside the extension policy above. Neither is a HUML or environment key.
Both are instance settings, stored in the same `settings` row as everything
else in this section.

**`file_version_limit`** caps how many versions of a file the server keeps.
The count includes the current version, so the default of 10 keeps up to 9
older versions per file. The range is 1 to 100. A lower limit takes effect
on each file's next replacement or restore, not retroactively, and every
retained version counts toward the project's storage quota. See
[Architecture](architecture.md) for how versions are stored.

**`chunk_size_bytes`** is only a preference the browser client sends as its
`PATCH` size, with a 5 MiB floor. The server stages each `PATCH` as its own
block regardless of size and accepts any body length, so other TUS clients
may use different chunk sizes without the server rejecting them. A larger
browser chunk means fewer round trips, nothing more.

---

## 1. The HUML file

Configuration files use HUML, not YAML or JSON. Sections are marked with
`::`, and the file starts with a version header:

```huml
%HUML v0.2.0

server::
  host: "0.0.0.0"
  port: 8080
  base_url: "http://localhost:8080"

database::
  url: "postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable"
  auto_migrate: true

auth::
  jwt_secret: "change-this-in-production"
```

`config.sample.huml` in the repository root is the annotated reference. Copy
it to `config.huml`, adjust it, and pass it with `-config config.huml`. A
missing file is not an error. The server falls back to defaults plus
environment variables.

Comments in the sample are worth reading rather than deleting: they carry
the traps (why `endpoint` stays empty on AWS, what `public_endpoint` is for,
why `trusted_proxies` is required behind a proxy).

---

## 2. Environment variables

Environment variables override the file. The prefix is `FILEMONK_`, and each
level of nesting is a double underscore:

```bash
FILEMONK_DATABASE__URL=postgres://...
FILEMONK_AUTH__JWT_SECRET=...
FILEMONK_SERVER__BASE_URL=https://files.example.com
FILEMONK_STORAGE__S3__BUCKET=my-bucket        # three levels, two "__"
```

A single underscore names nothing and is silently ignored: not warned about,
not logged. `FILEMONK_AUTH_JWT_SECRET` sets no key.

!!! warning
    This is not hypothetical. The README documented the single-underscore
    form for a long time, so a deployment could set
    `FILEMONK_AUTH_JWT_SECRET`, watch the server start, and be running on
    the sample secret. The sample value is now refused outright (next
    section), but for every other key the rule still holds: if a setting
    appears not to apply, count the underscores.

If a value seems stuck at its default, `/admin/settings` → System shows
where each tracked value actually came from (section 7).

---

## 3. Validation that refuses to start

The server stops rather than starting wrong. Each refusal guards a failure
mode that would otherwise be silent:

| Condition | Why it stops the server |
|---|---|
| `database.url` missing | No connection, no server. |
| `auth.jwt_secret` missing | Sessions cannot be signed. |
| `auth.jwt_secret` is `change-this-in-production` | That value ships in `config.sample.huml` and `docker-compose.yml`, so it is public. Anyone holding it can mint a token for any account. Generate with `openssl rand -base64 48`. |
| `auth.jwt_secret` shorter than 32 characters | Brute-forceable. |
| `server.base_url` missing or not absolute | CSRF protection compares every unsafe request's `Origin` against it. With no origin to compare against, the check would pass everything. A security control that cannot function stops the server instead of waving traffic through. |
| `features.enable_oidc` set with no `auth.oidc` providers | The other order, providers configured but the flag off, logs a warning instead, because it degrades to password login rather than locking anybody out. |
| An OIDC provider unreachable at boot | Starting without it means everyone who signs in that way is locked out, with nothing saying why. |
| `settings.encryption_key` present but not base64 decoding to exactly 32 bytes | Silently padding or hashing a short key would make a weak deployment look identical to a correct one. |

`server.base_url` deserves the emphasis it gets in
[Deployment](deployment.md): it must be the URL browsers actually reach, not
a container-internal address. The server compares every browser POST's
`Origin` against it. Behind a proxy with the wrong value, every login and
upload returns 403 `cross-origin request rejected`, which looks like a
broken app rather than a configuration error.

---

## 4. Key reference

Defaults below are what applies when neither file nor environment sets a
key. Copy the key names exactly, underscores and all.

### `server`

| Key | Type | Default | Notes |
|---|---|---|---|
| `host` | string | `"0.0.0.0"` | Bind address. |
| `port` | int | `8080` | |
| `base_url` | string | none (required) | Absolute URL browsers reach. Drives CSRF and share links, and decides whether session cookies are marked `Secure`. |
| `read_timeout` | duration | `"30s"` | Bounds request headers and ordinary request-body reads. Streaming uploads use it as an idle timeout and transfer-rate grace period. |
| `idle_timeout` | duration | `"120s"` | |
| `max_request_body_bytes` | int | `1048576` | 1 MiB default for ordinary JSON and form requests. TUS, WebDAV, and upload routes use their route-specific limits. |
| `trusted_proxies` | list of CIDRs | none | See section 5. |

### `database`

| Key | Type | Default | Notes |
|---|---|---|---|
| `url` | string | none (required) | One URL, not separate host/port/user fields. |
| `max_conns` | int | `20` | Connection pool size. |
| `auto_migrate` | bool | `false` | Runs pending migrations at startup. Convenient in development. In production, prefer migrating as a separate, reviewable step. |

### `auth`

| Key | Type | Default | Notes |
|---|---|---|---|
| `jwt_secret` | string | none (required) | See section 3. |
| `access_token_expiry` | duration | `"15m"` | |
| `refresh_token_expiry` | duration | `"168h"` | 7 days. |
| `oidc.<name>.client_id` | string | none | Providers are keyed by name (`auth.oidc.google...`). Requires `features.enable_oidc`. |
| `oidc.<name>.client_secret` | string | none | |
| `oidc.<name>.issuer_url` | string | none | |

### `rate_limit`

Set any limit to `0` to turn that limiter off. The server logs a warning at
boot for each disabled limiter. Per-address limits rely on
`server.trusted_proxies` when FileMonk runs behind a reverse proxy.

| Key | Type | Default | Notes |
|---|---|---|---|
| `login_attempts` | int | `10` | Failed sign-ins per client address. Successful sign-ins do not count. |
| `login_window` | duration | `"5m"` | Window for failed sign-in attempts. |
| `password_reset_requests` | int | `10` | Total password reset requests per client address. Throttled requests still return `202`. |
| `password_reset_request_window` | duration | `"5m"` | Window for per-address password reset requests. |
| `password_resets` | int | `3` | Password reset requests per account, to protect the recipient's mailbox. |
| `password_reset_window` | duration | `"15m"` | Window for per-account password resets. |
| `anonymous_uploads` | int | `30` | Public file-drop uploads per link and per client address. |
| `anonymous_upload_window` | duration | `"10m"` | Window for public file-drop uploads. |
| `share_password_failures` | int | `5` | Failed password attempts per public share link. |
| `share_password_window` | duration | `"1m"` | Window for failed share-link password attempts. |

### `settings`

| Key | Type | Default | Notes |
|---|---|---|---|
| `encryption_key` | base64, 32 bytes | `""` | See section 6. |
| `previous_encryption_key` | base64, 32 bytes | `""` | Accepted for decryption only, as part of the rotation path. |

### `storage`

| Key | Type | Default | Notes |
|---|---|---|---|
| `default_backend` | `"local"` or `"s3"` | `"local"` | Instance-wide backend assigned to every project. Project clients cannot override it. |

`storage.local`:

| Key | Type | Default | Notes |
|---|---|---|---|
| `root_dir` | path | `"data/storage"` | Resolved to an absolute path at startup. This value is seeded into `storage_locations` on first boot: a path that means different things depending on the working directory cannot serve as a stable location. |

`storage.s3`:

| Key | Type | Default | Notes |
|---|---|---|---|
| `endpoint` | string | `""` | Empty on AWS. See section 8. |
| `public_endpoint` | string | `""` | Where a *browser* reaches the store. See section 8. |
| `region` | string | `"us-east-1"` | |
| `bucket` | string | `""` | Required when the backend is used. |
| `access_key_id` | string | `""` | Empty = ambient AWS credential chain (preferred). |
| `secret_access_key` | string | `""` | |
| `force_path_style` | bool | `false` | `true` for SeaweedFS, MinIO, and RustFS. |
| `disable_ssl` | bool | `false` | Reaches a scheme-less endpoint over plain HTTP. Ignored when the endpoint already has a scheme. |

### `log`

| Key | Type | Default | Notes |
|---|---|---|---|
| `level` | string | `"info"` | One of `debug`, `info`, `warn`, `error`. |
| `format` | string | `"json"` | `json` or `text`. |

### `features`

| Key | Type | Default | Notes |
|---|---|---|---|
| `enable_registration` | bool | `false` | Whether an identity an OIDC provider vouches for may create its own account on first sign-in. Off by default: leaving it on meant enabling OIDC also opened self-registration to anyone the provider would authenticate. With it off, an administrator invites every account. |
| `enable_oidc` | bool | `false` | Master switch for OIDC sign-in. |
| `enable_metrics` | bool | `true` | Exposes a Prometheus endpoint. |
| `metrics_path` | string | `"/metrics"` | |

### Ignored keys

Five keys from earlier configurations no longer exist in `internal/config` and
are ignored if present in a HUML file or environment:

- `auth.pat_prefix` (PATs always use `fm_pat_`)
- `database.migrations_dir` (migrations are embedded in the binary)
- `server.write_timeout` (no global write timeout; avoids cutting off large downloads)
- `storage.local.base_url` (local files always stream through FileMonk)
- `storage.s3.presign_expiry` (presigned download URLs use a fixed two-minute lifetime)

The server still starts if these keys remain in your config file. Remove them
when convenient.

---

## 5. `server.trusted_proxies` and audit attribution

Nothing is trusted by default. Without this key, the server ignores
`X-Forwarded-For`, correctly, since anyone could send it, and attributes
every request to the proxy's own address: the audit log records one client
for the whole instance, and anything keyed on the client address collapses
to a global bucket.

```bash
FILEMONK_SERVER__TRUSTED_PROXIES='["127.0.0.1/32", "10.0.0.7/32"]'
```

Two details about how trust is applied, both in `internal/middleware/real_ip.go`:

- The server walks the forwarded list from the right, skipping addresses
  that are themselves trusted proxies. nginx *appends* the peer to whatever
  the client already sent, so the leftmost entry is attacker-chosen.
  Taking it is a bypass that makes rate limits and audit records report a
  number the caller picked.
- The server drops an unparseable CIDR entry rather than treating it as a
  wildcard, so a typo cannot silently widen trust.

List the networks your proxies are on, and nothing else. Anything listed can
claim to be any client, so `10.0.0.0/8` is a real concession if untrusted
machines share that range.

---

## 6. `settings.encryption_key`

This key encrypts storage credentials saved in the admin UI and the stored
SMTP relay password. Deployments that use external storage credentials and
an unauthenticated SMTP relay can leave it empty.

Both secrets use AES-256-GCM. A storage credential is bound to the
location type, endpoint, bucket, root, and addressing. The SMTP password is
bound to the relay host, port, username, and sender address.

```bash
openssl rand -base64 32
```

!!! warning
    **Back it up separately from the database.** Together, key and database
    are equivalent to the plaintext credential. Separately, neither is.
    That separation is the entire protection: it covers stolen dumps,
    read-only SQL compromise, and leaked replicas, and nothing else.

What it protects against is a real boundary, and only that boundary:
root on the host, code execution inside FileMonk, or an attacker holding
both the config and a database backup sees plaintext regardless.

### Losing it

A stored credential that cannot be decrypted stops the server booting:
silently failing storage is worse than no server. Recovery is manual SQL.
Set that location's `credential_mode` to `external`, delete its
`storage_credentials` row, then supply credentials some other way.

### Rotating it

1. Move the old value to `settings.previous_encryption_key`.
2. Put the new one in `settings.encryption_key`.
3. Deploy. Startup accepts both keys for decryption and re-seals stored
   storage credentials and the SMTP password under the current key.
4. Remove `previous_encryption_key` on the next deploy.

The previous key is accepted for decryption and never for encryption, so
there is no flag day, and a database backup restored next to the key that
was current when it was taken still opens.

---

## 7. Where each value came from

Administration → Settings → System shows the bootstrap configuration,
read-only and redacted. Values are shown as-is where they are not secret.
These five keys are secret, or decide where a secret comes from, and are
never displayed:

- `auth.jwt_secret`
- `settings.encryption_key`
- `settings.previous_encryption_key`
- `storage.s3.secret_access_key`
- `database.url`

Each reports whether it is configured, plus its source:
`environment (FILEMONK_AUTH__JWT_SECRET)` or
`config file (/opt/filemonk/config.huml)`. For `database.url` the scheme,
host, and database name are shown, so the connection can be identified
without exposing the embedded password to anyone who can open an admin page
or a screenshot of one.

This is the page that settles "did my environment variable take effect":
a secret whose value cannot be shown can still say where it came from.

---

## 8. S3 gotchas

Four values in `storage.s3` have traps the sample file annotates. They are
worth reading in one place.

**`endpoint` stays empty on AWS.** The region picks the endpoint, and
pinning `s3.amazonaws.com` sends every request to us-east-1 and collects a
redirect for buckets that live anywhere else. Set the endpoint for SeaweedFS,
MinIO, RustFS, R2, and other S3-compatible stores. Leave it empty on AWS.

**`public_endpoint` is for presigned URLs, not requests.** It names where a
*browser* reaches the store when that differs from where the server does. A
SeaweedFS container on a private network is the usual case. SigV4 signs the
`Host` header, so a URL built against `http://seaweedfs:9000` cannot be
rewritten after the fact. It has to be signed against the host the browser
will actually send. Leave it empty when both paths are the same.

**`force_path_style: true` for SeaweedFS, MinIO, and RustFS.** They address
buckets by path (`host/bucket`) rather than by subdomain (`bucket.host`).

**Empty credentials use the ambient AWS chain.** That means environment
variables, IRSA, or an instance profile, which is preferable to keys in a
file. Static keys in the config file work. A stored credential in the
database (sealed under `settings.encryption_key`) works too, and the ambient
chain leaves no long-lived key anywhere FileMonk can leak it from.

!!! note
    FileMonk keeps one active storage location per backend type (`local` and
    `s3`). The `storage` section of the file only matters until the first boot:
    it seeds `storage_locations` once, and from then on the database is
    authoritative and the file is ignored. Editing the bucket in the file
    after that changes nothing. If the local root in the database differs
    from the file, the server logs a warning saying the database wins.
    Bucket, endpoint, root, and addressing are edited in the admin UI, and
    frozen once a location holds data.
