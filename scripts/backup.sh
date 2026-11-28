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
# restore-drill.sh measures it.

set -euo pipefail
umask 077

DEST="${1:-}"
if [[ -z "$DEST" ]]; then
	echo "usage: $0 <destination-directory>" >&2
	exit 2
fi

: "${S3_ALIAS_URL:=http://seaweedfs:9000}"
: "${S3_ACCESS_KEY:=filemonk}"
: "${S3_SECRET_KEY:=devpassword}"
: "${S3_BUCKET:=filemonk}"

mkdir -p "$DEST"
chmod 700 "$DEST"

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "backup started $started_at -> $DEST"

# This script uses the db and s3-init services from Docker Compose.
# Back up local storage directories separately for projects that use them.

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
echo "copying objects"
mkdir -p "$DEST/objects"
DEST_ABS="$(cd "$DEST" && pwd)"

# Mount the destination and keep the copied objects owned by the invoking user.
aws_s3() {
	AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
		docker compose run --rm --no-deps -T \
		--user "$(id -u):$(id -g)" \
		-e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY \
		-v "$DEST_ABS/objects:/backup" \
		--entrypoint aws s3-init --endpoint-url "$S3_ALIAS_URL" "$@"
}

aws_s3 s3 cp "s3://$S3_BUCKET/" /backup/ --recursive --only-show-errors
objects="$(find "$DEST_ABS/objects" -type f | wc -l)"

# Compare the copy with the count across all pages of the bucket listing.
expected="$(aws_s3 s3api list-objects-v2 --bucket "$S3_BUCKET" \
	--query "length(Contents || \`[]\`)" --output json)"

if [[ "$objects" -lt "$expected" ]]; then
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
