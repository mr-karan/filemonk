---
title: Configuration
description: >-
  Every FileMonk setting, the HUML file and the FILEMONK_* environment
  variables that set it, and the settings an administrator changes at runtime.
---

# Configuration

FileMonk is configured in three tiers. Knowing which tier a setting belongs to
answers where to change it.

| Tier | Examples | Lives in | Edited |
|---|---|---|---|
| **Bootstrap** | `database.url`, `auth.jwt_secret`, listen address, `settings.encryption_key` | HUML file or environment variables | by redeploying |
| **Infrastructure** | storage locations and credentials, SMTP relay | `storage_locations` and `smtp_config` in PostgreSQL | admin UI, with constraints |
| **Policy** | upload limits, share rules, retention, email domains, `password_login_enabled` | `settings` row in PostgreSQL | admin UI |

Bootstrap values stay outside the database because the server needs them before
connecting to PostgreSQL or signing administrator sessions. Infrastructure and
policy settings live in PostgreSQL under **Administration > Settings** and
refresh across replicas every five seconds (SMTP refreshes on its next use
after the five-second cache expires).

This page covers the bootstrap tier and summarizes the runtime file settings.

## Runtime upload type policy

**Administration > Settings > Files** can restrict new files to a list of
filename extensions. `allowed_file_extensions` is empty by default, which leaves
uploads unrestricted. When the list is active, the server matches complete,
case-insensitive suffixes only. `.tar.gz` matches `backup.tar.gz`, and `.sh`
does not match `script.sh.txt`. This is not MIME validation, content
inspection, or malware scanning.

Extensions are normalized to lowercase dotted values, deduplicated, and sorted.
The policy accepts up to 100 entries, each up to 32 bytes. The server refuses
paths, whitespace, wildcards, and dot-only values. Files without a dot are
rejected while the list is active unless `allow_extensionless_files` is
enabled. Dotfiles match as suffixes, so `.env` needs an explicit `.env` entry.

The server enforces this rule on TUS creation and chunks, single-request
project uploads, authenticated and public shared uploads, WebDAV `PUT` and
`COPY`, and filenames introduced by rename or move. Existing files can still be
read, downloaded, deleted, or moved without changing their name. An API
rejection returns `415` with the `file_type_not_allowed` code and the active
policy.

## Other upload settings on the same page

Two more upload settings live under **Administration > Settings > Files**. Both
are stored in the database `settings` row, not in HUML or environment
variables.

**`file_version_limit`** caps how many versions of a file the server keeps,
including the current version. The default is 10 (up to 9 older versions per
file), with a range of 1 to 100. Lowering the limit takes effect on each file's
next replacement or restore, and retained versions of live files count toward
project quota. See [Architecture](architecture.md) for how versions are stored.

**`chunk_size_bytes`** sets the browser client's preferred TUS `PATCH` size,
with a 5 MiB floor. The server stages each `PATCH` as its own block regardless
of size, so other TUS clients can send any chunk size.

## Runtime storage and lifetime settings

Set these database-backed values under **Administration > Settings > Files**
or through `PUT /api/v1/admin/settings`.

| Key | Default | Effect |
|---|---|---|
| `default_ttl_days` | `0` | Lifetime inherited when the upload, folder, project, and teams supply none. Zero keeps files indefinitely when the cap is off. A positive default must fit within an active cap. |
| `max_ttl_days` | `0` | Maximum lifetime for new files and new versions in days. Zero turns the cap off. |
| `default_project_quota_bytes` | `0` | Quota for regular projects without a project or team quota. Zero allows unlimited storage. |
| `user_quota_bytes` | `0` | Quota across all projects for accounts without a user override. Zero allows unlimited storage. |
| `personal_quota_bytes` | `0` | Personal workspace quota for owners without a workspace override. Zero allows unlimited storage. |
| `personal_default_ttl_days` | `0` | Default personal workspace lifetime. Zero uses the effective cap when set and otherwise keeps files indefinitely. |
| `personal_max_ttl_days` | `0` | Personal workspace lifetime cap. With both caps set, the shorter cap applies. Zero uses `max_ttl_days`. |
| `trash_retention_days` | `30` | Days that deleted and expired files remain recoverable. Zero retains trash indefinitely. |

The settings page previews existing files affected by the saved cap. Select
**Apply to existing files** to queue an update. See
[File lifetimes](features/storage.md#4-what-a-lifetime-is).

## Runtime account and sign-in settings

These account policy settings live under **Administration > Settings > Accounts**
in the database `settings` row:

- **`allowed_email_domains`** restricts which email domains may be invited and
  which verified addresses may sign in through SSO (checked on every SSO
  sign-in, not only at creation). Empty allows invitations and existing SSO
  accounts on any domain, but blocks OIDC self-registration unless
  `registration_email_domains` is set.
- **`registration_email_domains`** limits which verified domains can create
  their own account. Empty uses `allowed_email_domains`.
- **`registration_requires_approval`** (default `false`) keeps self-registered
  accounts out until an administrator approves them. See
  [Sign-up](features/authentication.md#sign-up).
- **`password_login_enabled`** (default `true`) turns local password sign-in,
  invitations, and password resets off while OIDC is active. Requires OIDC to
  be enabled and the acting administrator to have a linked SSO identity. See
  [Authentication](features/authentication.md) for details and break-glass
  recovery.

---

## 1. The HUML file

Configuration files use HUML, not YAML or JSON. Sections use `::`, and the file
starts with a version header:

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

`config.sample.huml` in the repository root is the annotated reference. Copy it
to `config.huml`, edit it, and pass `-config config.huml`. You can omit
`-config` to run with built-in defaults and environment variables alone. If you
pass `-config` pointing to a missing path, the server falls back to defaults
and environment variables. A syntax error or unreadable file stops startup.

An unknown key in the file does not stop startup, so an old key cannot take a
working server down. The server ignores the key and logs a warning with its full
path and the names that are valid there:

```json
{"level":"WARN","msg":"ignoring an unknown key in the config file","key":"storage.s3.buket","known_keys":"access_key_id, bucket, disable_ssl, endpoint, force_path_style, public_endpoint, region, secret_access_key"}
```

---

## 2. Environment variables

Environment variables override values from the HUML file, and can configure the
server without any file at all. The prefix is `FILEMONK_`, with a double
underscore (`__`) between each level of nesting:

```bash
FILEMONK_DATABASE__URL=postgres://...
FILEMONK_AUTH__JWT_SECRET=...
FILEMONK_SERVER__BASE_URL=https://files.example.com
FILEMONK_STORAGE__S3__BUCKET=my-bucket        # three levels, two "__"
```

Startup validates every `FILEMONK_*` environment variable against the server's
configuration schema and exits with an error if any variable is unrecognized.
This catches typos and single-underscore names like `FILEMONK_AUTH_JWT_SECRET`
before the server boots with a default value. The only non-config variable
allowed under the `FILEMONK_` prefix is `FILEMONK_ADMIN_PASSWORD`, used by
`-create-admin`.

To confirm where a secret value came from, check **Administration > Settings >
System** (section 7).

---

## 3. Validation that refuses to start

The server exits on invalid bootstrap configuration instead of starting in a
degraded state:

| Condition | Why it stops the server |
|---|---|
| Unrecognized `FILEMONK_*` environment variable | Prevents typos or single-underscore names from silently falling back to defaults. |
| `database.url` missing | The server cannot connect to PostgreSQL. |
| `auth.jwt_secret` missing | Sessions cannot be signed. |
| `auth.jwt_secret` is `change-this-in-production` | That sample value is public in the repository, so anyone holding it can mint tokens for any account. Generate one with `openssl rand -base64 48`. |
| `auth.jwt_secret` shorter than 32 characters | Too short to resist brute force. |
| `server.base_url` missing or not an absolute URL | CSRF protection compares unsafe browser requests against this origin. Without an origin, the control cannot run. |
| `features.enable_oidc` set with no `auth.oidc` providers | Providers configured while `features.enable_oidc` is `false` log a warning instead, because password login still works. |
| Invalid `auth.oidc.<name>` configuration when `features.enable_oidc` is `true` | Rejects provider names outside `^[a-z0-9][a-z0-9_-]{0,31}$`, empty `client_id`, missing `issuer_url` (except built-in `github` and `google`), or an `issuer_url` that is not absolute, contains a query/fragment, or uses plain `http` on a non-loopback host. |
| An OIDC provider unreachable at boot | Starting without it locks out OIDC users without an obvious error. |
| `server.trusted_proxies` entry that is not a CIDR block | The proxy middleware drops entries it cannot parse, so a typo would silently trust nothing. |
| `server.additional_base_urls` entry that uses a different scheme from `server.base_url`, is listed twice, or is not written the way a browser sends it: lowercase, with no path or default port, and with an international name in its `xn--` form | Cookie names and `Secure` flags are chosen once from `server.base_url`. CSRF checks and SSO callbacks compare the exact text. |
| `features.metrics_addr` not `host:port`, or on the public server's port and address | The metrics listener would fail to bind or shadow the public server. |
| `settings.encryption_key` present but not base64 decoding to 32 bytes | Rejects malformed keys instead of padding or hashing a weak value. |
| `webhooks.allowed_ranges` entry that is not a CIDR block | A typo would open the wrong range or none at all. |

`filemonk-server -migrate` loads only `database` configuration (plus unknown
`FILEMONK_*` validation), so it does not require `auth.jwt_secret` or
`server.base_url`.

`server.base_url` or an entry in `server.additional_base_urls` must match the
exact origin browsers use to reach FileMonk.
Behind a proxy with the wrong value, every browser login and upload returns 403
`cross-origin request rejected`.

---

## 4. Key reference

Defaults below apply when neither a HUML file nor an environment variable sets
the key.

### `server`

| Key | Type | Default | Notes |
|---|---|---|---|
| `host` | string | `"0.0.0.0"` | Bind address. |
| `port` | int | `8080` | Listen port. |
| `base_url` | string | none (required) | Absolute URL browsers reach. Drives CSRF, share links, and cookie `Secure` flags. |
| `additional_base_urls` | list of URLs | none | Other addresses for the same instance. See [Several hostnames](deployment.md#several-hostnames). |
| `read_timeout` | duration | `"30s"` | Bounds request headers and ordinary request-body reads. Streaming uploads use it as an idle timeout and transfer-rate grace period. |
| `idle_timeout` | duration | `"120s"` | HTTP keep-alive idle timeout. |
| `max_request_body_bytes` | int | `1048576` | 1 MiB default for ordinary JSON and form requests. TUS, WebDAV, and multipart upload routes enforce their own limits. |
| `trusted_proxies` | list of CIDRs | none | See section 5. |

### `database`

| Key | Type | Default | Notes |
|---|---|---|---|
| `url` | string | none (required) | PostgreSQL connection URL. |
| `max_conns` | int | `20` | Connection pool size. |
| `auto_migrate` | bool | `false` | Runs embedded migrations at startup when `true`. In production, leave it `false` and run `filemonk-server -migrate` before starting replicas. |

On an empty database, the migration command and startup with
`auto_migrate: true` apply the same baseline. Repeated runs report the schema
version as current.

### `auth`

| Key | Type | Default | Notes |
|---|---|---|---|
| `jwt_secret` | string | none (required) | See section 3. |
| `access_token_expiry` | duration | `"15m"` | Short-lived JWT lifetime. |
| `refresh_token_expiry` | duration | `"168h"` | 7 days. |
| `oidc.<name>.client_id` | string | none | Providers are keyed by name (`^[a-z0-9][a-z0-9_-]{0,31}$`, e.g. `auth.oidc.zitadel...`). Requires `features.enable_oidc`. See [Authentication](features/authentication.md). |
| `oidc.<name>.client_secret` | string | none | Provider client secret. May be empty for PKCE-only public clients. |
| `oidc.<name>.issuer_url` | string | none | Exact OIDC issuer URL from `/.well-known/openid-configuration`. Must be `https` (or `http` on `localhost`, `127.0.0.1`, or `::1`). Optional for built-in `github` and `google`. |
| `oidc.<name>.display_name` | string | `<name>` | Label shown on the sign-in button ("Sign in with …"). |
| `oidc.<name>.scopes` | list of strings | `["openid", "profile", "email"]` | OAuth scopes requested from the provider. `openid` is always included. |

### `rate_limit`

Set any limit to `0` to disable that limiter. The server logs a warning at boot
for each disabled limiter. Per-address limits require `server.trusted_proxies`
behind a reverse proxy. Limiters live in each replica's memory, so multi-replica
deployments that need a cluster-wide ceiling should enforce one at the proxy.

| Key | Type | Default | Notes |
|---|---|---|---|
| `login_attempts` | int | `10` | Failed sign-ins per client address. Successful sign-ins do not count. |
| `login_window` | duration | `"5m"` | Window for failed sign-in attempts. |
| `password_reset_requests` | int | `10` | Password reset requests per client address. Throttled requests still return `202`. |
| `password_reset_request_window` | duration | `"5m"` | Window for per-address password reset requests. |
| `password_resets` | int | `3` | Password reset requests per account, protecting the recipient's mailbox. |
| `password_reset_window` | duration | `"15m"` | Window for per-account password resets. |
| `anonymous_uploads` | int | `30` | Public file-drop uploads per link and per client address. |
| `anonymous_upload_window` | duration | `"10m"` | Window for public file-drop uploads. |
| `share_password_failures` | int | `5` | Failed password attempts per public share link. |
| `share_password_window` | duration | `"1m"` | Window for failed share-link password attempts. |
| `agent_calls` | int | `120` | Tool calls and file transfers by [AI agents](guides/agents.md), per access token or connected app. |
| `agent_call_window` | duration | `"1m"` | Window for agent calls. |

### `settings`

| Key | Type | Default | Notes |
|---|---|---|---|
| `encryption_key` | base64, 32 bytes | `""` | See section 6. |
| `previous_encryption_key` | base64, 32 bytes | `""` | Accepted for decryption only during key rotation. |

### `storage`

| Key | Type | Default | Notes |
|---|---|---|---|
| `default_backend` | `"local"` or `"s3"` | `"local"` | Instance-wide backend assigned to every project. Project APIs cannot override it. |

`storage.local`:

| Key | Type | Default | Notes |
|---|---|---|---|
| `root_dir` | path | `"data/storage"` | Resolved to an absolute path at startup and seeded into `storage_locations` on first boot. |

`storage.s3`:

| Key | Type | Default | Notes |
|---|---|---|---|
| `endpoint` | string | `""` | Leave empty on AWS. See section 8. |
| `public_endpoint` | string | `""` | Endpoint browsers use for presigned URLs when it differs from `endpoint`. See section 8. |
| `region` | string | `"us-east-1"` | AWS region. |
| `bucket` | string | `""` | Required when the S3 backend is used. |
| `access_key_id` | string | `""` | Empty uses the ambient AWS credential chain. |
| `secret_access_key` | string | `""` | Empty uses the ambient AWS credential chain. |
| `force_path_style` | bool | `false` | Set `true` for SeaweedFS, MinIO, and RustFS. |
| `disable_ssl` | bool | `false` | Uses plain HTTP for a scheme-less endpoint. Ignored when `endpoint` includes a scheme. |

### `log`

| Key | Type | Default | Notes |
|---|---|---|---|
| `level` | string | `"info"` | One of `debug`, `info`, `warn`, or `error`. |
| `format` | string | `"json"` | `json` or `text`. |

### `features`

| Key | Type | Default | Notes |
|---|---|---|---|
| `enable_registration` | bool | `false` | Allows a verified OIDC identity to create its own non-admin account on first sign-in. Requires a non-empty `allowed_email_domains` or `registration_email_domains` list; while both are empty, no account is created. Off by default so an administrator invites every account. |
| `enable_oidc` | bool | `false` | Master switch for OIDC sign-in. See [Authentication](features/authentication.md). |
| `enable_metrics` | bool | `true` | Exposes the Prometheus metrics endpoint. |
| `metrics_path` | string | `"/metrics"` | HTTP path for Prometheus scraping. |
| `metrics_addr` | string | `""` | `host:port` for a separate metrics listener, such as `127.0.0.1:9100`. When set, the public server no longer serves metrics. Empty serves them on the public server. |
| `enable_mcp` | bool | `true` | Lets [AI agents](guides/agents.md) work with files at `/mcp`, with an access token or by signing in from the app. |

### `webhooks`

| Key | Type | Default | Notes |
|---|---|---|---|
| `enabled` | bool | `false` | Lets project admins send file and folder changes to other systems. Needs `settings.encryption_key`. A server that starts with this off cancels every delivery that was still waiting. |
| `allowed_ranges` | list of CIDRs | none | Private ranges webhooks may reach, over HTTPS or plain HTTP. Without it they reach only public addresses, over HTTPS. |

Webhooks connect directly and ignore `HTTP_PROXY` and `HTTPS_PROXY`. See
[Webhooks](guides/webhooks.md) for how to add and receive them.

---

## 5. `server.trusted_proxies` and audit attribution

Nothing is trusted by default. Without `server.trusted_proxies`, the server
ignores `X-Forwarded-For` and attributes every request to the proxy's address.
That collapses per-address rate limits into one shared bucket and records the
proxy's IP in every audit row.

```huml
server::
  trusted_proxies::
    - "127.0.0.1/32"
    - "10.0.0.7/32"
```

As an environment variable, a list is a JSON array or comma-separated values:

```bash
FILEMONK_SERVER__TRUSTED_PROXIES='["127.0.0.1/32", "10.0.0.7/32"]'
FILEMONK_SERVER__TRUSTED_PROXIES='127.0.0.1/32,10.0.0.7/32'
```

Two rules govern how `internal/middleware/real_ip.go` resolves client IP
addresses:

- The server walks `X-Forwarded-For` from the right, skipping configured
  trusted proxies. Reverse proxies append the peer address, so the leftmost
  entry is client-controlled.
- An unparseable CIDR entry is dropped instead of treated as a wildcard, so a
  typo cannot widen trust.

List only the networks your proxies occupy. Any listed address can assert any
client IP.

---

## 6. `settings.encryption_key`

This key encrypts storage credentials saved in the admin UI, the stored SMTP
relay password, and webhook signing secrets using AES-256-GCM. Deployments that
use external storage credentials, an unauthenticated SMTP relay, and no webhooks
can leave it empty.

A storage credential is bound to the location's type, endpoint, bucket, root,
and addressing. The SMTP password is bound to the relay host, port, username,
and sender address.

```bash
openssl rand -base64 32
```

!!! warning
    **Back it up separately from the database.** Together, key and database
    reveal the plaintext credentials. Separately, neither does. This boundary
    protects against stolen dumps, read-only SQL compromise, and leaked
    replicas.

### Losing the key

A stored credential that cannot be decrypted stops the server from booting.
Recovery requires manual SQL: set that location's `credential_mode` to
`external`, delete its `storage_credentials` row, and supply credentials
externally.

A webhook whose signing secret cannot be decrypted sends nothing. Its deliveries
fail with "signing secret cannot be read" until you replace the secret.

### Rotating the key

1. Move the old value to `settings.previous_encryption_key`.
2. Put the new value in `settings.encryption_key`.
3. Deploy. Startup accepts both keys for decryption and re-seals stored storage
   credentials, the SMTP password, and webhook secrets under the current key.
4. Remove `settings.previous_encryption_key` on the next deploy.

Because the previous key decrypts existing ciphertext without writing new
ciphertext, restored backups encrypted under the old key still open during
rotation.

---

## 7. Where each value came from

**Administration > Settings > System** displays bootstrap configuration in
read-only form. Non-secret values appear directly. Five keys are redacted:

- `auth.jwt_secret`
- `settings.encryption_key`
- `settings.previous_encryption_key`
- `storage.s3.secret_access_key`
- `database.url`

Each redacted key reports whether it is configured and where it came from, such
as `environment (FILEMONK_AUTH__JWT_SECRET)` or
`config file (/opt/filemonk/config.huml)`. For `database.url`, the page shows
the scheme, host, and database name without exposing the password.

---

## 8. S3 gotchas

Four `storage.s3` keys have common pitfalls:

**Leave `endpoint` empty on AWS.** The AWS SDK resolves the endpoint from
`region`. Pinning `s3.amazonaws.com` routes requests to `us-east-1` and causes
redirects for buckets in other regions. Set `endpoint` for SeaweedFS, MinIO,
RustFS, Cloudflare R2, and other S3-compatible stores.

**`public_endpoint` is for browser presigned URLs.** Set it when browsers reach
the object store at a different host than the server does, such as SeaweedFS on
a private Docker network. SigV4 signs the `Host` header, so URLs must be signed
against the browser-reachable host. Leave it empty when both paths use the same
host.

**Set `force_path_style: true` for SeaweedFS, MinIO, and RustFS.** These stores
address buckets by path (`host/bucket`) rather than subdomain (`bucket.host`).

**Leave static keys empty to use the ambient AWS chain.** Environment
variables, IRSA, or an instance profile avoid storing long-lived keys in config
files or PostgreSQL.

!!! note
    FileMonk keeps one active storage location per backend type (`local` and
    `s3`). The `storage` config section seeds `storage_locations` on first boot.
    After that, PostgreSQL is authoritative and changes to `storage` in the
    config file or environment are ignored (a differing local root logs a
    warning). Edit storage settings in the admin UI; identity fields freeze
    once a location holds files or active uploads.
