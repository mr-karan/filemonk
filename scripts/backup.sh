#!/usr/bin/env bash
#
# Take a consistent-enough backup of both halves of FileMonk's state.
#
# There are two halves and they drift independently: PostgreSQL holds the
# namespace — who owns what, where it lives, what it is called — and object
# storage holds the bytes. A backup of one without the other restores to a
# system that either lists files it cannot serve, or holds bytes nothing
# references.
#
# Order matters. The database is dumped FIRST, then the objects are copied.
# That ordering is deliberate and it is the safe one: an object written after
# the dump is invisible to the restored database, which is a leaked object the
# reconciler will report. The reverse order loses the bytes for a row that does
# exist, which reads to a user as a corrupted file. Given a choice between
# paying for storage nobody references and showing someone a file that will not
# open, take the first.
#
# This does not stop writes. Anything uploaded between the dump and the end of
# the object copy is in the gap — that is the recovery point objective, and
# restore.sh measures it.

set -euo pipefail
umask 077

DEST="${1:-}"
if [[ -z "$DEST" ]]; then
	echo "usage: $0 <destination-directory>" >&2
	exit 2
fi

: "${S3_ALIAS_URL:=http://minio:9000}"
: "${S3_ACCESS_KEY:=filemonk}"
: "${S3_SECRET_KEY:=devpassword}"
: "${S3_BUCKET:=filemonk}"

mkdir -p "$DEST"
chmod 700 "$DEST"

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "backup started $started_at -> $DEST"

# This runs against the compose stack: it shells into the `db` and `minio-init`
# services by name. On a deployment that is not this compose project — a managed
# Postgres, a systemd unit, real S3 — the docker compose calls below are what
# needs replacing, and there is no point pretending otherwise with a connection
# string that was accepted and then ignored. A PGURL variable used to be read
# here and never used.
#
# It also copies only what is in the S3 bucket. Files on the local backend are
# not included, so an instance with any project on local storage needs those
# directories backed up separately — the manifest would otherwise report success
# over an incomplete copy.

# ── Database ────────────────────────────────────────────────────────────────
# --clean --if-exists so the restore does not require an empty database, and
# a custom-format dump so it can be restored selectively if it ever has to be.
echo "dumping database"
docker compose exec -T db pg_dump \
	--username=filemonk \
	--dbname=filemonk \
	--format=custom \
	--clean \
	--if-exists \
	> "$DEST/filemonk.dump"
chmod 600 "$DEST/filemonk.dump"

db_done_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# A seam for the restore drill, and a no-op otherwise.
#
# The window this backup cannot avoid is between the dump and the end of the
# object copy, and the interesting half of it is deletions: an object removed in
# here was in the dump and is missing from the copy, so the restore lists a file
# that will not open. Proving that is handled means acting inside the window,
# which a drill cannot do from outside a synchronous script — it would be
# racing. This hook lets it act at exactly the right moment instead.
if [[ -n "${BACKUP_MIDPOINT_HOOK:-}" ]]; then
	echo "running BACKUP_MIDPOINT_HOOK"
	eval "$BACKUP_MIDPOINT_HOOK"
fi

# ── Objects ─────────────────────────────────────────────────────────────────
# `mc mirror` rather than a filesystem copy of MinIO's data directory: the
# bytes on disk are an implementation detail of the server, while the object
# listing is the contract. This also works unchanged against real S3.
echo "mirroring objects"

# The destination is mounted into the one-shot container, so the objects land
# on the host rather than in a container filesystem that disappears with it.
# An earlier version mirrored to a path that was never mounted: mc reported
# three files transferred, the script reported success, and the backup
# contained no objects at all. A backup that lies about what it holds is worse
# than no backup, because nobody goes looking for the real one.
mkdir -p "$DEST/objects"
DEST_ABS="$(cd "$DEST" && pwd)"

# Run as the invoking user so the backup belongs to whoever took it. Without
# this the files land owned by root: the operator cannot read their own backup
# without sudo, and cannot delete an old one at all — which turns cleanup into
# a job for a container and makes the whole thing feel radioactive.
docker compose run --rm -T \
	--user "$(id -u):$(id -g)" \
	-e MC_CONFIG_DIR=/tmp/.mc \
	-v "$DEST_ABS/objects:/backup" \
	--entrypoint sh minio-init -c "
	mc alias set src '$S3_ALIAS_URL' '$S3_ACCESS_KEY' '$S3_SECRET_KEY' >/dev/null &&
	mc mirror --overwrite --quiet 'src/$S3_BUCKET' /backup
"

objects="$(find "$DEST_ABS/objects" -type f | wc -l)"

# Cross-check against the store rather than trusting the copy. The two numbers
# disagreeing means the mirror silently dropped something, which is the failure
# this whole script exists to prevent.
expected="$(docker compose run --rm -T --entrypoint sh minio-init -c "
	mc alias set src '$S3_ALIAS_URL' '$S3_ACCESS_KEY' '$S3_SECRET_KEY' >/dev/null &&
	mc ls -r 'src/$S3_BUCKET' | wc -l
" 2>/dev/null | tr -d '[:space:]')"

if [[ -n "$expected" && "$objects" -lt "$expected" ]]; then
	echo "backup incomplete: copied $objects objects, store holds $expected" >&2
	exit 1
fi

finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

cat > "$DEST/manifest.txt" <<EOF
started_at=$started_at
database_dumped_at=$db_done_at
finished_at=$finished_at
bucket=$S3_BUCKET
objects=$objects
dump_bytes=$(stat -c%s "$DEST/filemonk.dump" 2>/dev/null || echo 0)
EOF
chmod 600 "$DEST/manifest.txt"

echo "backup finished $finished_at"
cat "$DEST/manifest.txt"
