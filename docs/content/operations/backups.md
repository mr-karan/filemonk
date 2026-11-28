---
title: Backups and restore drills
---

# Backups and restore drills

FileMonk's state has two halves: PostgreSQL for the namespace and storage for
the file bytes. Backing up one without the other does not produce a restorable
backup. `scripts/backup.sh` captures PostgreSQL, S3 objects, and the Compose
local storage volume into hard-linked incremental snapshots.
`scripts/restore-drill.sh` proves the backup restores end to end.

---

## 1. The two halves

| Half | Lives in | Holds |
|---|---|---|
| The namespace | PostgreSQL | Users, projects, folders, file rows, revisions, shares, settings, and audit logs. |
| The bytes | S3-compatible bucket and local storage volume | File contents and retained versions. |

They drift independently, and restoring only one fails silently:

- A database restored without matching objects lists files that fail on
  download.
- Objects restored without a matching database hold unreferenced bytes that
  cost storage and never appear in the UI.

Both directions look healthy until someone opens a file. Back up both halves in
one run and verify restores by downloading files, not only listing them.

---

## 2. What `backup.sh` does

Pass the same destination directory on every run so incremental syncing and
hard-linked snapshots reuse unchanged bytes:

```bash
./scripts/backup.sh /var/backups/filemonk
```

The script sets `umask 077`, creates the destination with mode `0700`, and
takes a non-blocking `flock` lock on `<destination>/.backup.lock` so concurrent
runs cannot collide. Then it runs these steps:

1. **Dumps PostgreSQL first** into a staging directory using
   `pg_dump --format=custom` (`filemonk.dump`).
2. **Runs `BACKUP_MIDPOINT_HOOK`** if set (used by `restore-drill.sh` to purge
   a file mid-backup; a no-op otherwise).
3. **Verifies active storage locations** in PostgreSQL:
   - Fails if an active `local` location uses a root other than
     `/var/lib/filemonk/files`.
   - Fails if an active `s3` location uses a bucket other than `$S3_BUCKET`.
4. **Syncs the S3 bucket incrementally** into `<destination>/s3-mirror/` via
   the `s3-init` service (`amazon/aws-cli`):
   `aws s3 sync "s3://$S3_BUCKET/" /mirror/ --delete --exact-timestamps --only-show-errors`.
5. **Creates an immutable snapshot** in the staging directory using `rsync -a`
   inside the `api` container for both `objects/` (from `s3-mirror/`) and
   `local/` (from `/var/lib/filemonk/files`). When `<destination>/latest`
   exists, `rsync` passes `--link-dest=/backup/latest/<name>` so unchanged
   files are hard-linked to the previous snapshot while changed files get their
   own copy. Linking against the previous snapshot instead of the writable
   `s3-mirror/` keeps earlier snapshots immutable when later syncs remove or
   overwrite objects.
6. **Writes `manifest.txt`** containing `started_at`, `database_dumped_at`,
   `finished_at`, `bucket`, `objects`, `local_objects`, and `dump_bytes`.
7. **Publishes the snapshot atomically** by moving the staging directory to
   `<destination>/snapshots/<UTC-timestamp>-<id>` and swapping the
   `<destination>/latest` symlink to point at it.

### Snapshot directory layout

```text
/var/backups/filemonk/
├── .backup.lock
├── s3-mirror/                       # Persistent incremental S3 mirror
├── latest -> snapshots/20261128T023000Z-a1b2c3d4
└── snapshots/
    └── 20261128T023000Z-a1b2c3d4/
        ├── filemonk.dump            # PostgreSQL custom-format dump
        ├── objects/                 # S3 snapshot (hard-linked to prior snapshot)
        ├── local/                   # Local volume snapshot (hard-linked to prior snapshot)
        └── manifest.txt
```

Keep `<destination>` on a filesystem that supports hard links.

### Environment variables

| Variable | Default | Notes |
|---|---|---|
| `S3_ALIAS_URL` | `http://seaweedfs:9000` | S3 endpoint passed to `--endpoint-url`. |
| `S3_ACCESS_KEY` | `filemonk` | Development credential. Replace in production. |
| `S3_SECRET_KEY` | `devpassword` | Development credential. Replace in production. |
| `S3_BUCKET` | `filemonk` | Bucket to sync. Must match the active S3 location in PostgreSQL. |

### Why PostgreSQL is dumped before objects are copied

The backup does not pause writes, so changes between the two steps land in the
window:

- A file written after the dump is absent from the dump and present in the
  object copy. That leaves an unreferenced object, which is harmless.
- A file deleted after the dump was present in the dump. Because FileMonk
  queues object deletions for a two-hour grace period (section 8), the bytes
  still reach the object sync and snapshot.

Dumping the database first ensures the restored namespace never points at
missing bytes.

---

## 3. Compose coupling

`scripts/backup.sh` targets this repository's Compose services by name:

- `docker compose exec -T db pg_dump ...` and `psql` for the dump and storage
  checks.
- `docker compose run --rm --no-deps -T ... --entrypoint aws s3-init ...` for
  `aws s3 sync`.
- `docker compose run --rm --no-deps -T ... api` for `rsync --link-dest` over
  `s3-mirror/` and `/var/lib/filemonk/files`.

Outside this Compose project (managed PostgreSQL, AWS S3, or host-based
deployments), replace those calls with host `pg_dump`, `aws s3 sync`, and
`rsync --link-dest` against your database, bucket, and local storage directory,
preserving the same dump-first order and snapshot layout.

---

## 4. What `backup.sh` does not cover

`manifest.txt` reports success without these items, so back them up separately:

- `settings.encryption_key` (and `settings.previous_encryption_key` during
  rotation).
- Your HUML configuration file or environment secret store (`database.url`,
  `auth.jwt_secret`, OIDC secrets, and storage settings).

!!! warning
    A database restored without `settings.encryption_key` refuses to boot if
    any storage location uses `stored` credential mode or if an encrypted SMTP
    password is stored. Keep the key backed up separately from the database
    snapshots so neither backup alone reveals plaintext credentials.

---

## 5. The drill: `restore-drill.sh`

```bash
COMPOSE_PROJECT_NAME=filemonk-drill ./scripts/restore-drill.sh /tmp/filemonk-drill
```

`scripts/restore-drill.sh` tests the full backup and restore loop against a
throwaway Compose stack using `docker-compose.yml:docker-compose.drill.yml` on
shifted ports (app on `8090`, SeaweedFS on `9010`, PostgreSQL on `5442`) so it
can run beside a live stack.

1. Brings up a clean Compose project with `--build`.
2. Creates an S3-backed project (`drill`) and uploads three files
   (`before-1.txt` to `before-3.txt`) over TUS.
3. Switches `FILEMONK_DRILL_DEFAULT_BACKEND=local`, creates a local-backed
   project (`drill-local`), and uploads `before-local.txt`.
4. Takes the first snapshot with `scripts/backup.sh`, then uploads
   `before-4.txt`.
5. Takes a second snapshot with `BACKUP_MIDPOINT_HOOK` deleting and purging
   `before-3.txt` between the dump and object sync, and asserts that unchanged
   files in `s3-mirror/`, `objects/`, and `local/` share inodes with the first
   snapshot.
6. Uploads two gap files (`during-1.txt`, `during-2.txt`) after the backup.
7. Destroys containers and volumes (`docker compose down -v`).
8. Restores PostgreSQL (`DROP DATABASE` / `CREATE DATABASE` and `pg_restore`),
   syncs `objects/` back to S3, and restores `local/` back to
   `/var/lib/filemonk/files` via `rsync`.
9. Verifies that all five pre-backup files (four S3 and one local) exist and
   download with exact contents, with zero unreadable rows and zero gap rows.

The drill prints measured RPO and RTO values and exits `0` (`DRILL PASSED`) or
non-zero (`DRILL FAILED`).

!!! warning
    The drill deletes containers and volumes for the target Compose project. It
    refuses to run unless `COMPOSE_PROJECT_NAME` contains `drill` or
    `FILEMONK_DRILL_FORCE=1` is set.

---

## 6. Restoring for real

Read this sequence before an incident.

!!! danger "Restoring overwrites live data"
    Dropping and recreating the database replaces every table. Syncing objects
    overwrites matching keys. Confirm `$SNAPSHOT` and your target environment
    twice, and take a safety dump of the current database before touching it.

Stop the application first so it cannot write while you restore:

```bash
SNAPSHOT=/var/backups/filemonk/latest   # or /var/backups/filemonk/snapshots/<name>
cat "$SNAPSHOT/manifest.txt"

docker compose stop api
```

Take a safety dump, recreate the database, and restore `filemonk.dump`:

```bash
docker compose exec -T db pg_dump -U filemonk -d filemonk --format=custom \
  > "/tmp/pre-restore-$(date -u +%Y%m%dT%H%M%SZ).dump"

docker compose exec -T db psql -U filemonk -d postgres \
  -c 'DROP DATABASE IF EXISTS filemonk' \
  -c 'CREATE DATABASE filemonk'

docker compose exec -T db pg_restore \
  --username=filemonk --dbname=filemonk --exit-on-error \
  < "$SNAPSHOT/filemonk.dump"
```

Restore S3 objects from `$SNAPSHOT/objects` (add `--dryrun` first to preview;
omit `--endpoint-url` on AWS S3):

```bash
S3_ALIAS_URL="${S3_ALIAS_URL:-http://seaweedfs:9000}"
S3_ACCESS_KEY="${S3_ACCESS_KEY:-filemonk}"
S3_SECRET_KEY="${S3_SECRET_KEY:-devpassword}"
S3_BUCKET="${S3_BUCKET:-filemonk}"

# Dry run first
AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
  docker compose run --rm --no-deps -T \
  -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY \
  -v "$SNAPSHOT/objects:/restore:ro" \
  --entrypoint aws s3-init --endpoint-url "$S3_ALIAS_URL" \
  s3 sync /restore/ "s3://$S3_BUCKET/" --dryrun

# Restore objects without --delete
AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
  docker compose run --rm --no-deps -T \
  -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY \
  -v "$SNAPSHOT/objects:/restore:ro" \
  --entrypoint aws s3-init --endpoint-url "$S3_ALIAS_URL" \
  s3 sync /restore/ "s3://$S3_BUCKET/" --only-show-errors
```

Do not pass `--delete` when restoring to S3. Leaving extra objects in place is
safer than deleting bytes that a live or restored row might still reference.

If any project uses local storage, restore `$SNAPSHOT/local` into the server's
storage volume:

```bash
docker compose run --rm --no-deps -T --user 0:0 \
  -v "$SNAPSHOT/local:/restore:ro" \
  --entrypoint rsync api -a --chown=1000:1000 /restore/ /var/lib/filemonk/files/
```

Run migrations if restoring a dump from an older release, then start `api` and
verify readiness:

```bash
docker compose run --rm --no-deps api -migrate
docker compose up -d api
curl -fsS http://localhost:8080/health/ready | jq .
```

Verify database and storage coherence before opening traffic:

```bash
docker compose exec -T db psql -U filemonk -d filemonk -c "
  SELECT (SELECT count(*) FROM files)                     AS files,
         (SELECT count(*) FROM pending_object_deletions
           WHERE delete_after < now())                    AS overdue_deletions;"
```

Then trigger `storage_reconciler` from **Administration > Jobs** and check that
`filemonk_reconciler_missing_objects` is `0`. Finally, download one file
through the UI to confirm end-to-end delivery.

---

## 7. Systemd units

`deploy/systemd/` provides service and timer units for scheduled backups and
drills:

```bash
sudo cp deploy/systemd/filemonk-{backup,restore-drill}.{service,timer} /etc/systemd/system/
sudo systemctl enable --now filemonk-backup.timer filemonk-restore-drill.timer
systemctl list-timers 'filemonk-*'
```

Edit `WorkingDirectory`, `User`, and the destination path before enabling
them. The units default to `/opt/filemonk`, user `filemonk`, and
`/var/backups/filemonk` (reusing the same destination so `s3-mirror/` and
hard-linked `snapshots/` stay incremental).

| Timer | Schedule | Jitter | Catches up |
|---|---|---|---|
| `filemonk-backup.timer` | nightly, 02:30 | 15 min | yes, `Persistent=true` |
| `filemonk-restore-drill.timer` | weekly, Sunday 04:00 | 30 min | yes, `Persistent=true` |

Both units run with `Nice=10` and `IOSchedulingClass=idle`. Configure two
deployment-specific choices yourself:

- **Snapshot pruning.** Neither unit deletes old directories under
  `snapshots/`. Add a retention script or `tmpfiles.d` rule matching your
  policy (deleting an older snapshot frees only blocks not hard-linked by a
  newer snapshot).
- **Failure alerts.** Uncomment and wire `OnFailure=` in both service units so
  a failed backup or drill pages an operator.

---

## 8. The two-hour rule

Deleted objects (including pruned versions from `file_revisions`) are queued in
`pending_object_deletions` and kept for the two-hour grace period returned by
`object_deletion_grace()` before `object_reaper` deletes them.

!!! warning
    If a backup takes longer than two hours from dump start to snapshot
    completion, raise the grace period. Otherwise an object purged early in the
    backup can be reaped before the object sync reaches it, producing a dump
    that references missing bytes.

---

## 9. The encryption key and configuration

Store these separately from snapshot directories:

- `settings.encryption_key` (and `settings.previous_encryption_key` during
  rotation).
- Your HUML config file or environment secret definitions (`database.url`,
  `auth.jwt_secret`, OIDC credentials, and storage wiring).

See [Deployment](../deployment.md) for key rotation and recovery procedures.
