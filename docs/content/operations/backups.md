---
title: Backups and restore drills
---

# Backups and restore drills

FileMonk's state has two halves, and a backup of one without the other is not
a backup. `scripts/backup.sh` takes both. `scripts/restore-drill.sh` proves,
on a schedule, that what you are keeping actually restores.

---

## 1. The two halves

| Half | Lives in | Holds |
|---|---|---|
| The namespace | PostgreSQL | Who owns what, where it lives, what it is called: every user, project, folder, file row, share and audit entry |
| The bytes | Object storage (S3-compatible) | The file contents themselves |

They drift independently, and each one-without-the-other has its own failure
mode:

- Database only restores to a system that lists files it cannot serve.
  Every page renders. Every download fails. This reads to a user as corruption.
- Objects only restores to a system that holds bytes nothing references,
  storage nobody pays attention to, billed indefinitely, invisible from the UI.

Both directions look healthy until somebody opens a file, which is why the
backup takes the pair and the drill checks downloads, not listings.

---

## 2. What `backup.sh` does

```bash
./scripts/backup.sh /path/to/destination
```

1. Dumps the database first, `pg_dump --format=custom --clean
   --if-exists`, so the restore does not need an empty database and can be
   selective if it ever has to be.
2. Fires `BACKUP_MIDPOINT_HOOK`, if set (a seam for the drill, a no-op
   otherwise).
3. Copies the objects with `aws s3 cp "s3://$S3_BUCKET/" /backup/ --recursive`
   from the bucket into `destination/objects/` through the `s3-init` service
   (`amazon/aws-cli`). The copy runs against the S3 API rather than a
   filesystem copy of SeaweedFS's data directory. The bytes on disk are an
   implementation detail of the server, while the S3 API is the contract. The
   same command works unchanged against real S3.
4. Cross-checks the copy by counting the files landed locally, counting the
   bucket's objects with `aws s3api list-objects-v2`, and exiting 1 if the
   copy holds fewer. A copy that silently dropped an object is the failure
   this script exists to prevent.
5. Writes `manifest.txt`: start time, dump-completion time, finish time,
   bucket, object count, and dump size.

The copy runs as the invoking user and lands on the host, because the
destination is mounted into the one-shot container. An earlier version copied
to a container path that was never mounted. The client reported three files,
the script reported success, and the backup contained no objects at all. A
backup that lies about what it holds is worse than no backup, because nobody
goes looking for the real one.

Connection settings come from the environment:

| Variable | Default | Notes |
|---|---|---|
| `S3_ALIAS_URL` | `http://seaweedfs:9000` | S3 endpoint passed to `--endpoint-url` |
| `S3_ACCESS_KEY` | `filemonk` | Dev credential, replace in production |
| `S3_SECRET_KEY` | `devpassword` | Dev credential, replace in production |
| `S3_BUCKET` | `filemonk` | Bucket to copy |

### Dump first, then objects, and why that direction is safe

The backup does not stop writes, so anything that happens between the two
steps lands in the gap. The gap has two halves with very different outcomes:

- An object written after the dump is invisible to the restored database,
  a leaked object. Harmless, and the reconciler reports it.
- An object deleted before the copy ran was in the dump and is missing
  from the copy, so the restore hands back a file that lists and will not open.

Choosing "dump, then copy" makes the unavoidable loss the harmless kind. The
deletion half is covered separately: deletion is queued and the bytes are held
for two hours (see below), so an object deleted mid-backup still reaches the
copy.

---

## 3. The compose coupling

`backup.sh` is written against this repository's compose stack. Two calls
run against services by name:

```bash
docker compose exec -T db pg_dump ...                                 # the dump
docker compose run --rm --no-deps -T ... --entrypoint aws s3-init ... # the object copy
```

On a deployment outside this compose project, such as managed Postgres, a
systemd unit, or AWS S3, replace those two calls. Point `pg_dump` at your
database directly, and run `aws s3 cp --recursive` (or `aws s3 sync`) from the
host or a cron container. A `PGURL` variable that was read here and never used
was removed so the script does not accept a connection string it ignores.

---

## 4. What it does not cover

The manifest will report success anyway, so this list matters:

- Files on the local backend. The script copies the S3 bucket only. An
  instance with any project on local storage is not fully backed up by this
  script, and needs those directories copied separately.
- The encryption key (`settings.encryption_key`), see below.
- The config file.

!!! warning
    A database restored without its encryption key will not boot if any
    storage location is in `stored` credential mode. The two together are
    equivalent to the plaintext credential. The two apart are each useless to
    an attacker. Keep that property: back the key up separately, not inside
    the database backup.

---

## 5. The drill: `restore-drill.sh`

```bash
COMPOSE_PROJECT_NAME=filemonk-drill ./scripts/restore-drill.sh /tmp/filemonk-drill
```

A backup nobody has restored is a hope, not a plan. The drill runs the whole
loop end to end against a throwaway stack, and it is even more tightly bound
to this repository's `docker-compose.yml` than `backup.sh` is: it logs in as
the seeded dev admin account and drives the real TUS upload API on the
compose app container. Pointing it at another deployment means rewriting the
script, not swapping two calls.

1. Bring up a clean compose project, always with `--build`. Without
   `--build`, compose reuses whatever image already exists, which once cost
   two drill runs validating a binary from the day before instead of the
   code actually being tested.
2. Seed three files through the real TUS upload path, so what is backed up is
   what the application actually writes.
3. Take a backup, with `BACKUP_MIDPOINT_HOOK` deleting and purging
   `before-3.txt` between the dump and the object copy, the exact window the
   ordering exists to protect.
4. Write two more files during the gap. These are expected to be lost. The
   point is to find out how, because a row without its object is worse than
   a clean absence.
5. Destroy everything: `docker compose down -v`.
6. Restore: recreate the database from the dump, then copy the objects back
   with `aws s3 cp --recursive`.
7. Verify: all three seeded files present and downloadable, zero rows
   without objects, zero gap rows left behind.

It reports two numbers:

- RPO, the recovery point: the backup window in seconds, what survived,
  and, notably, `rows without objects`, which must be zero.
- RTO, the recovery time: destroy-to-serving-seconds.

The exit code is the signal. Zero means `DRILL PASSED`. Non-zero means
the backup you are keeping would not have restored. Let the unit fail loudly
rather than logging and returning success.

!!! warning
    The drill is destructive to the compose project it is pointed at. It
    removes containers and volumes. It refuses to run against a project whose
    name does not contain `drill` unless `FILEMONK_DRILL_FORCE=1` is set.

It runs on shifted ports (`docker-compose.drill.yml`: app on 8090, SeaweedFS
on 9010, Postgres on 5442) so it never has to wait for the live stack. A drill
that requires an outage is a drill that gets skipped.

Run it after any change to storage or backup configuration, and read the
numbers rather than the exit code: an RTO that creeps from two minutes to
forty is a fact about your restore you want to know before the incident.

---

## 6. Restoring for real

The drill restores into a throwaway stack. This is the same sequence aimed at
an instance you care about. Read it before you need it.

!!! danger "Both steps overwrite live data"

    `pg_restore --clean` drops and recreates every object in the target
    database. `aws s3 cp --recursive` overwrites matching objects in the target
    bucket. If you point either at the wrong database or bucket you will
    destroy the thing you were trying to recover. Confirm `$BACKUP` and your
    target twice, and take a fresh dump of the current state first even if you
    believe it is broken. A corrupt database you still have is worth more than
    one you overwrote.

Stop the application first. Restoring underneath a running server gives it a
database that changes shape mid-query, and its writes race yours.

```bash
BACKUP=/var/backups/filemonk/2026-09-03T0200Z   # the directory to restore FROM
cat "$BACKUP/manifest.txt"                      # confirm the date and object count

docker compose stop api
```

Take the safety dump, then restore the database. `--clean --if-exists` is
already baked into the dump, so `pg_restore` will drop what it replaces:

```bash
docker compose exec -T db pg_dump -U filemonk -d filemonk --format=custom \
  > "/tmp/pre-restore-$(date -u +%Y%m%dT%H%M%SZ).dump"

docker compose exec -T db pg_restore \
  --username=filemonk --dbname=filemonk --clean --if-exists \
  < "$BACKUP/filemonk.dump"
```

Then restore the objects. Run with `--dryrun` first to see what will upload,
then run again without `--dryrun`. Because `--network host` uses the host
network, point `S3_ALIAS_URL` at a host-reachable endpoint
(`http://localhost:9000` for the local Compose stack). Omit `--endpoint-url`
when restoring to AWS S3:

```bash
S3_ALIAS_URL="${S3_ALIAS_URL:-http://localhost:9000}"
S3_ACCESS_KEY="${S3_ACCESS_KEY:-filemonk}"
S3_SECRET_KEY="${S3_SECRET_KEY:-devpassword}"
S3_BUCKET="${S3_BUCKET:-filemonk}"
S3_REGION="${S3_REGION:-us-east-1}"

# Dry run: lists what would upload, changes nothing.
docker run --rm --network host \
  -v "$BACKUP/objects:/restore:ro" \
  -e AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" \
  -e AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
  -e AWS_DEFAULT_REGION="$S3_REGION" \
  amazon/aws-cli:2.42.5 \
  --endpoint-url "$S3_ALIAS_URL" \
  s3 cp /restore/ "s3://$S3_BUCKET/" --recursive --dryrun

# For real.
docker run --rm --network host \
  -v "$BACKUP/objects:/restore:ro" \
  -e AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" \
  -e AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
  -e AWS_DEFAULT_REGION="$S3_REGION" \
  amazon/aws-cli:2.42.5 \
  --endpoint-url "$S3_ALIAS_URL" \
  s3 cp /restore/ "s3://$S3_BUCKET/" --recursive
```

Note that `aws s3 cp --recursive` does not delete extra objects in the target
bucket (unlike `aws s3 sync --delete`). Leaving objects the backup does not
know about in place is the safe direction. An object with no row is invisible
and gets collected later, while a row with no object is a file that lists and
will not open.

Start the server and verify before you let anyone in. `migrate` runs at boot,
so a dump from an older release is brought forward automatically:

```bash
docker compose up -d api
curl -fsS localhost:8080/health/ready | jq .
```

Readiness only proves it can reach both stores. Two more checks decide whether
the restore is actually coherent.

First, does the database describe roughly what the backup contained? Compare
the row count against the `objects=` line in the manifest you read at the
start, and check nothing is stuck in the deletion queue past its grace period:

```bash
docker compose exec -T db psql -U filemonk -d filemonk -c "
  SELECT (SELECT count(*) FROM files)                     AS files,
         (SELECT count(*) FROM pending_object_deletions
           WHERE delete_after < now())                    AS overdue_deletions;"
```

`files` will not equal `objects` exactly, because a purge that was mid-grace
when the dump ran leaves an object with no row. It should be close, and
`overdue_deletions` should be zero once `object_reaper` has run.

No SQL can tell you whether the bytes are really in the bucket, so let the
reconciler answer that against the store itself: trigger `storage_reconciler`
from the admin jobs page and read `filemonk_reconciler_missing_objects`. Zero
means every file row has its bytes. A non-zero count is exactly the number of
files that will list and fail to download, and it is the number that decides
whether this restore is finished.

Last, download one file through the UI. A green readiness probe and a clean
reconciler pass still have not proven a byte left the bucket.

---

## 7. The systemd units

```bash
sudo cp deploy/systemd/filemonk-{backup,restore-drill}.{service,timer} /etc/systemd/system/
sudo systemctl enable --now filemonk-backup.timer filemonk-restore-drill.timer
systemctl list-timers 'filemonk-*'
```

Adjust `WorkingDirectory`, `User` and the destination first: they assume
`/opt/filemonk`, a `filemonk` user, and `/var/backups/filemonk/`.

| Timer | Schedule | Jitter | Catches up |
|---|---|---|---|
| `filemonk-backup.timer` | nightly, 02:30 | ±15 min | yes, `Persistent=true` |
| `filemonk-restore-drill.timer` | weekly, Sunday 04:00 | ±30 min | yes, `Persistent=true` |

The jitter keeps a fleet from stampeding the object store at the same second.
`Persistent=true` means a backup that was missed because the machine was off
runs on the next boot. A skipped backup should not stay skipped. Destinations
are timestamped, so a bad backup never overwrites the last good one, and both
units run at low CPU and I/O priority (`Nice`, `IOSchedulingClass=idle`) so
they never compete with serving files.

Weekly rather than nightly for the drill, because it rebuilds an image and
runs a full destroy-and-restore. The thing it protects against changes slowly.

### Two decisions deliberately left open

- Pruning. Nothing deletes old backups. How many to keep is a retention
  policy, and one invented by a unit file is one nobody chose. Add a prune
  step or a `tmpfiles.d` rule with the number you actually want.
- Notification. Both units carry a commented `OnFailure=` line. Wire it to
  something a person reads. A backup that fails silently every night is worse
  than no backup, because you will believe you have one.

---

## 8. The two-hour rule

Deletion is queued, and object bytes (including retained versions in
`file_revisions`) are held for the 2-hour grace period returned by the
`object_deletion_grace()` SQL function before the reaper removes them. That
window exists to cover this backup: it guarantees an object referenced by the
dump is still present when the object copy runs, whatever the backup's own
timing.

!!! warning
    If your backup takes longer than two hours, raise the grace period.
    Past the window, an object purged early in the backup can be gone before
    the object copy reaches it: the dump references bytes the copy does not
    hold, and the restore hands back a file that lists and will not open. The
    failure is silent and only appears on the day someone needs the restore.

The drill's midpoint deletion is this rule under test: `before-3.txt` is
purged between the dump and the object copy and must still come back, which it
does precisely because its bytes outlive the backup.

---

## 9. The encryption key and the config file

Back these up apart from the database dumps, not inside them:

- `settings.encryption_key`. Loses stored credentials without it, and gains
  them with it. Separately, neither piece is useful to an attacker.
- The HUML config file: `database.url`, `auth.jwt_secret`,
  `settings.encryption_key`, endpoint and bucket wiring. Without it a restore
  has the data and not the plumbing.

Losing the key while any location is in `stored` mode stops the server
booting. Recovery is manual SQL: set that location's `credential_mode` to
`external` and delete its `storage_credentials` row. Rotation is
`previous_encryption_key`: credentials re-seal under the new key the first
time they are read, which happens at startup. The full procedure, and every
other irreversible setting, is in [Deployment](../deployment.md).
