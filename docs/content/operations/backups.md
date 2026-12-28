---
title: Backups and restore drills
description: >-
  Back up the FileMonk database and files together with one script, restore them
  step by step, schedule nightly runs, and test the backup with a drill.
---

# Backups and restore drills

FileMonk keeps two kinds of data. PostgreSQL holds the accounts, folders,
permissions, and the list of files. The storage holds their contents. You need both
from the same backup. A database without its contents lists files that do not open.

`scripts/backup.sh` copies both and keeps dated snapshots.
`scripts/restore-drill.sh` proves that a backup restores.

## Take a backup

The script works with the release Compose file and with a checkout of the
repository. For the release Compose file, download the script into the directory
that holds `docker-compose.yml` and `.env`. Use the tag of the release you run:

```bash
curl -fsSLO https://raw.githubusercontent.com/mr-karan/filemonk/v0.7.0/scripts/backup.sh
bash backup.sh /var/backups/filemonk
```

In a checkout, run `./scripts/backup.sh /var/backups/filemonk`.

Pass the same directory every time. The script then downloads only what changed,
and unchanged files share disk space between snapshots through hard links. The
directory needs a filesystem that supports hard links. FileMonk can stay online.

Each run creates one snapshot:

```text
/var/backups/filemonk/
├── latest -> snapshots/20261128T023000Z-a1b2c3d4
├── s3-mirror/                 # working copy of the bucket, reused by every run
└── snapshots/
    └── 20261128T023000Z-a1b2c3d4/
        ├── filemonk.dump      # the database
        ├── objects/           # files from S3
        ├── local/             # files from local storage
        └── manifest.txt       # times, counts, and the bucket name
```

`latest` changes only after a run succeeds. A second run that starts while one is
active stops with an error.

### What to back up separately

The snapshot does not contain these. Keep them in another place, because someone
who has them and the database can read the stored credentials:

- `settings.encryption_key`, and `settings.previous_encryption_key` while you
  replace it.
- `.env` or your configuration file, with the JWT secret and the OIDC secrets.

!!! warning
    Without the encryption key, a restored server does not start if a storage
    location uses stored credentials. If only the mail server does, FileMonk starts
    but cannot send mail.

### Back up another setup

The script calls the Compose services `db`, `s3-init`, and `api` by name. For a
managed database or a server without Compose, do the same steps with your own
tools, in this order:

1. `pg_dump --format=custom`
2. `aws s3 sync` for the bucket, or `rsync` for the storage directory

The database comes first. A file added after step 1 is only an unused object in the
copy. A file deleted after step 1 is still in storage because of the two-hour rule.

For Compose, these variables change what the script uses for S3: `S3_ALIAS_URL`
(endpoint), `S3_ACCESS_KEY`, `S3_SECRET_KEY`, and `S3_BUCKET`. The default is what
`s3-init` uses and the bucket in the database.

### The two-hour rule

FileMonk removes deleted contents from storage two hours after the deletion. A
backup that takes longer can miss contents that its database copy still lists.
`manifest.txt` records when each run started and finished. If you come close to two
hours, raise the period in the SQL function `object_deletion_grace()`.

## Restore a backup

Try this on a spare machine before you need it. On a new machine, or after losing
the volumes, start the database and the store and create the bucket first:

```bash
docker compose up -d --wait db seaweedfs
docker compose run --rm --no-deps -T s3-init
```

!!! danger "This replaces the live data"
    The steps drop the current database and overwrite files in storage. Check the
    snapshot and the machine before you start.

1. Choose the snapshot, read its manifest, and stop FileMonk:

    ```bash
    SNAPSHOT=/var/backups/filemonk/latest
    cat "$SNAPSHOT/manifest.txt"
    docker compose stop api
    ```

2. Save the current database, in case you chose the wrong snapshot:

    ```bash
    docker compose exec -T db pg_dump -U filemonk -d filemonk --format=custom \
      > "pre-restore-$(date -u +%Y%m%dT%H%M%SZ).dump"
    ```

3. Restore the database:

    ```bash
    docker compose exec -T db psql -U filemonk -d postgres \
      -c 'DROP DATABASE IF EXISTS filemonk' \
      -c 'CREATE DATABASE filemonk'

    docker compose exec -T db pg_restore \
      --username=filemonk --dbname=filemonk --exit-on-error \
      < "$SNAPSHOT/filemonk.dump"
    ```

4. If the manifest names a bucket, restore the files to S3. Add `--dryrun` to see
   the list first. Do not add `--delete`.

    ```bash
    S3_BUCKET="$(sed -n 's/^bucket=//p' "$SNAPSHOT/manifest.txt")"

    docker compose run --rm --no-deps -T \
      -v "$SNAPSHOT/objects:/restore:ro" \
      --entrypoint aws s3-init s3 sync /restore/ "s3://$S3_BUCKET/" --only-show-errors
    ```

5. If you use local storage, restore the files to the volume:

    ```bash
    docker compose run --rm --no-deps -T --user 0:0 \
      -v "$SNAPSHOT/local:/restore:ro" \
      --entrypoint rsync api -a --chown=1000:1000 /restore/ /var/lib/filemonk/files/
    ```

6. If this is a copy and the live server still runs, first
   [stop the copy from sending](#stop-a-copy-from-sending-mail-and-webhooks). Then
   start FileMonk with the release that made the backup:

    ```bash
    docker compose run --rm --no-deps api -migrate
    docker compose up -d api
    curl -fsS http://localhost:8080/health/ready
    ```

7. Check the result before you let people in. Sign in and download a few files. Then
   run `storage_reconciler` under **Administration > Jobs**, and check that
   `filemonk_reconciler_missing_objects` is `0`. One run checks up to 500 files, so
   a large instance needs several. If `filemonk_reconciler_unknown_objects` is not
   `0`, the storage is newer than the database. The server log names each object that
   the database does not know, and nothing deletes them.

### Stop a copy from sending mail and webhooks

The database holds the mail setup, the webhooks, and the webhook deliveries that
still wait. A server started from a copy can therefore mail real people and send
webhooks to real systems. Before you start it:

1. Remove the mail setup from the copy. Check first that you are on the machine with
   the copy:

    ```bash
    docker compose exec -T db psql -U filemonk -d filemonk -c 'DELETE FROM smtp_config'
    ```

2. Set `webhooks.enabled` to `false` in its configuration, or
   `FILEMONK_WEBHOOKS__ENABLED=false`. The server then cancels every waiting delivery
   when it starts. To test webhooks on the copy, first run
   `DELETE FROM webhook_endpoints` in the same way.

## Test the backup with a drill

From a checkout of the repository:

```bash
COMPOSE_PROJECT_NAME=filemonk-drill ./scripts/restore-drill.sh /tmp/filemonk-drill
```

The drill builds a separate stack on ports 8090, 9010, and 5442, so it can run
beside a live server. It uploads files to S3 and local storage, backs them up,
deletes one during the backup, destroys the stack, restores it, and compares every
file. It ends with `DRILL PASSED` or `DRILL FAILED`, and with the time the restore
took.

It tests the scripts and not your own snapshots. Also restore a real snapshot on a
spare machine from time to time.

!!! warning
    The drill deletes the containers and volumes of its Compose project. It refuses
    to run unless `COMPOSE_PROJECT_NAME` contains `drill` or you set
    `FILEMONK_DRILL_FORCE=1`.

## Run it on a schedule

`deploy/systemd/` in the repository has units for a backup every night at 02:30 and
a drill every Sunday at 04:00. They expect a checkout in `/opt/filemonk`, a user
called `filemonk`, and backups in `/var/backups/filemonk`. Edit those first, then:

```bash
sudo cp deploy/systemd/filemonk-{backup,restore-drill}.{service,timer} /etc/systemd/system/
sudo systemctl enable --now filemonk-backup.timer filemonk-restore-drill.timer
systemctl list-timers 'filemonk-*'
```

Two things are left to you:

- **Old snapshots.** Nothing deletes them. Remove old directories under
  `snapshots/` on a schedule that suits you.
- **Failures.** Set `OnFailure=` in both service files to something a person reads.
  Copy the snapshots to another machine as well.
