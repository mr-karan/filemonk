---
title: Deployment
---

# Deploying FileMonk

What an operator needs to know before the first start, and the handful of
things that are irreversible afterwards.

This is not a tutorial. It is the list of decisions that are hard to undo, in
the order you will meet them.

---

## 1. Required configuration

The server refuses to start without these. That is deliberate: each one has a
failure mode that is silent if it is merely wrong.

| Key | Why it stops the server |
|---|---|
| `database.url` | One URL, not separate host/port/user/password fields. |
| `auth.jwt_secret` | At least 32 characters. The sample value is refused outright: it is published in this repository, so anyone holding it can mint a token for any account. Generate with `openssl rand -base64 48`. |
| `server.base_url` | CSRF protection is defined against it. With no origin to compare against, the check would pass everything, so a security control that cannot function stops the server instead of waving traffic through. |

### `server.base_url` must be the URL browsers actually reach

Not `http://localhost:8080`, not the container's internal address. Every
browser POST's `Origin` is compared against it. Get it wrong behind a proxy and
every login and upload returns 403 `cross-origin request rejected`, which looks
like a broken app rather than a configuration error.

### Environment variables take a double underscore per level

```bash
FILEMONK_DATABASE__URL=postgres://...
FILEMONK_AUTH__JWT_SECRET=...
FILEMONK_SERVER__BASE_URL=https://files.example.com
FILEMONK_STORAGE__S3__BUCKET=my-bucket
```

A single underscore names nothing and is silently ignored. This is not a
hypothetical: the README documented the single-underscore form for a long time,
so a deployment could set `FILEMONK_AUTH_JWT_SECRET`, watch the server start,
and be running on the sample secret. The sample value is now refused, but the
rule still holds for every other key. If a setting appears not to apply, count
the underscores. `/admin/settings` shows where each value came from.

### Behind a reverse proxy

Set `server.trusted_proxies` to the proxy's address or CIDR. Without it,
`X-Forwarded-For` is ignored, correctly, since anyone could send it, and the
audit log attributes every action to the proxy.

---

## 2. Storage: the first boot decides more than it looks

FileMonk supports one active storage location per backend type (`local` and
`s3`). On first boot the `storage` section of the config file seeds the
`storage_locations` table. From then on the database is authoritative and the
file is ignored. Bucket, endpoint, root, and addressing are edited in the admin
UI, and once a location holds data they are frozen. A stored credential is
sealed against them, and repointing a location that holds files would orphan
everything in it.

So the values at first start matter more than the values in the file.

### Set the local root even for an S3-only deployment

```bash
FILEMONK_STORAGE__LOCAL__ROOT_DIR=/var/lib/filemonk/files   # the image's default
```

A local location is seeded whether or not anything uses it. If its directory is
not writable the backend is logged and left unregistered. The server still
starts, and `checkProjectBackends` refuses to start only if a project actually
stores there. Project creation rejects an unconfigured backend with a clear
message.

### The encryption key

`settings.encryption_key` protects storage credentials entered through the admin
UI and the stored SMTP relay password. Storage credentials supplied in the
config file or by an instance role never touch it.

```bash
openssl rand -base64 32
```

- Back it up separately from the database. Together they are equivalent to
  the plaintext credentials. Separately, neither is.
- Losing it while any location is in `stored` mode stops the server booting.
  Recovery needs manual SQL. Set that location's `credential_mode` to
  `external` and delete its `storage_credentials` row.
- To rotate, move the old value to `previous_encryption_key` and put the
  new one in `encryption_key`. Stored storage credentials and the SMTP password
  re-seal under the new key at startup. Remove the previous key on the next
  deploy.

---

## 3. Do not deploy `docker-compose.yml` as it stands

It is the development stack. It ships known passwords for Postgres and
SeaweedFS, a development JWT secret, a development encryption key, and
Postgres and SeaweedFS published to the host. It is fine on a laptop and
wrong on a server. Use it as a reference for the services and wiring, not as
a deployment artifact.

---

## 4. What a lifetime actually is

Two windows, and they stack.

- A file's TTL (`default_ttl_days`, or a folder's, or a team's) decides when it
  stops being live. Reaching it moves the file **to the trash**, not to
  oblivion.
- `trash_retention_days` then decides how long it stays recoverable.

A 7-day TTL with 30-day retention keeps the bytes for 37 days. The retention
window is the undo, not part of the lifetime. Setting `trash_retention_days`
to 0 keeps the trash forever, which also means expired files are never
reclaimed. Know this before turning it off on an instance that relies on
TTLs to control storage.

Saving over a file through WebDAV keeps the previous content as a version of
the same file, so an editor that writes a truncated file is recoverable. Each
retained version is one more stored copy, and versions of live files count
toward the project's quota. The instance keeps 10 versions per file by default,
including the current one. See [Version history](features/versions.md).

---

## 5. Deleting is not immediate, on purpose

Purging a file does not remove its bytes. It queues them in
`pending_object_deletions`, and a job removes them once the grace period
returned by the `object_deletion_grace()` SQL function (**2 hours**) has
passed.

This exists to make backups consistent. `backup.sh` dumps the database and then
copies the objects. Anything deleted between those two steps was in the dump
and is missing from the copy, so the restore hands back a file that lists and
will not open. Holding the bytes past the length of any backup means a dump can
always find what it references.

If your backup takes longer than two hours, raise the grace period. The
failure it prevents is silent and only appears on the day someone needs the
restore.

Watch `filemonk_pending_object_deletions`. A small steady number is the queue
working. A number that only grows means the reaper cannot reach the object
store, and every entry is storage being paid for.

---

## 6. Backups

`scripts/backup.sh` is written against this repository's compose stack. It
runs against the `db` and `s3-init` services by name. On any other deployment
those two calls are what you replace.

What it does not cover, and needs backing up separately:

- Files on the local backend. It copies the S3 bucket only. An instance with
  any project on local storage is not fully backed up by this script, and the
  manifest will still report success.
- The encryption key and the config file.

### Put both on a schedule

`deploy/systemd/` has units for this:

```bash
sudo cp deploy/systemd/filemonk-{backup,restore-drill}.{service,timer} /etc/systemd/system/
sudo systemctl enable --now filemonk-backup.timer filemonk-restore-drill.timer
systemctl list-timers 'filemonk-*'
```

Nightly backup, weekly drill. Adjust `WorkingDirectory`, `User` and the backup
destination first, since they assume `/opt/filemonk` and a `filemonk` user.

Two things the units deliberately do not decide for you:

- Pruning. Nothing deletes old backups. How many to keep is a retention
  policy, and one invented by a unit file is one nobody chose. Add a prune step
  or a `tmpfiles.d` rule with the number you actually want.
- Notification. Both units have a commented `OnFailure=` line. Wire it to
  something a person reads. A backup that fails silently every night is worse
  than no backup, because you will believe you have one.

The drill's exit code is the signal. A non-zero code means the backup you are
keeping would not have restored.

`scripts/restore-drill.sh` proves the loop end to end against a throwaway stack:
seed, back up, write and delete during the window, destroy everything, restore,
and check what came back. It reports a measured RPO and RTO. Run it after any
change to storage or backup, and read the numbers rather than the exit code.

---

## 7. Accounts, invitations and mail

How somebody gets an account, and what happens when they cannot get in, is its
own set of decisions, several of which are irreversible in the same way the
ones above are. Registration is off by default, and an administrator invites
every account. The email domain allowlist is empty by default, which means no
restriction. Without SMTP there is no self-service password reset. An
administrator re-invites instead.

---

## 8. Rollbacks that lose data

Migrating down past these destroys things. Migrating up is safe.

| Below | What is lost |
|---|---|
| `000013` | Every trashed file and folder row, and their objects are orphaned in the bucket. |
| `000014` | `storage_credentials`, the only copy of any credential entered through the UI. |
| `000015` | All team ownership, team project access, and team limits. |
| `000018` | Queued object deletions. Those objects are already unreferenced, so they become orphans nothing can find. The reconciler walks rows, and their rows are gone. |
| `000019` | The `purpose` on invitations and reset tokens. Outstanding ones survive but become indistinguishable, so retirement stops being able to scope itself and retires all of them. |
| `000020` | The relay configuration, including the sealed SMTP password. |
| `000030` | Every staged upload session, its blocks, and every completion receipt. Migrating up also ends the sessions of the earlier upload pipeline, so deploy when nobody is mid-upload. A binary older than this migration cannot run against a schema at or past it: it writes columns that no longer exist. Rolling the image back means migrating down first. |
| `000033` | Version history. The down migration refuses to run while any retained version or replacement upload exists, so it is not a quick exit. |
| `000034` | `folder.rename` and `folder.delete` on **every** share-scoped role, custom ones included, not just the built-in editor. The down migration has to remove them from all of them, because leaving a role holding a permission its scope no longer allows is a state the scope trigger rejects on the next write. Re-granting a custom role's folder permissions after rolling back up is manual. |
| `000038` | Custom role assignments. The down migration restores the legacy `role` enum column and sets it to `viewer` for every project member, team access row, and share grant holding a custom role, which is all a 0.1.x binary can read. Take a dump before deploying. |

Index builds in `000013` and `000017` are not `CONCURRENTLY` (golang-migrate
runs each migration in a transaction, which forbids it). They take an exclusive
lock for the length of the build, nothing on a fresh database, seconds at
small scale. On a table with millions of rows, build them by hand with
`CONCURRENTLY` and mark the version applied instead.

---

## 9. Operational notes

- A transient object-store outage at boot stops the server: the S3 backend
  checks the bucket on startup. With `restart: unless-stopped` or systemd
  `Restart=on-failure` this self-heals.
- Migrations are embedded in the binary, not read from disk. `auto_migrate`
  is the only in-repo path to applying them. Startup says which schema version
  it reached: `applied database migrations from=N to=M`, or `database schema
  already current version=N` when there was nothing to do. After a release that
  depends on a migration, that line is what distinguishes "the new binary is
  serving" from "the new behaviour is live"; a dirty schema is refused loudly
  and needs a person.
- Alerts for the silent failures are in `deploy/prometheus/alerts.yml`. Most
  of that file fires when the service is visibly unwell. The last group fires
  when it is working fine and quietly losing track of data.
  `filemonk_reconciler_missing_objects` (a file that lists and will not
  download), `filemonk_pending_object_deletions` (the deletion queue not
  draining), and stalled uploads. Those are the ones nobody notices until
  somebody opens a file.
- A cursor-based pass verifies checksums every 30 minutes.
  The reconciler re-reads ten objects per pass in content creation order
  (skipping anything over 64 MiB or written in the last 15 minutes) and hashes
  them against the digest recorded at upload. On S3 this is egress, which is
  why it walks in small batches rather than sweeping at once. Findings persist
  until a clean full pass completes. A mismatch is reported and never repaired:
  the correct bytes are not available to the job, and overwriting either side
  would destroy what a restore needs. `FilemonkChecksumMismatch` alerts on it.
