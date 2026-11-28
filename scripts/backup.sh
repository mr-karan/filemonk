#!/usr/bin/env bash
# Dump PostgreSQL before copying storage so the deletion grace period protects
# every object referenced by the dump throughout the backup window.

set -euo pipefail
umask 077

DEST="${1:-}"
if [[ -z "$DEST" ]]; then
	echo "usage: $0 <destination-directory>" >&2
	exit 2
fi

mkdir -p "$DEST"
DEST="$(cd "$DEST" && pwd)"
chmod 700 "$DEST"
exec 9>"$DEST/.backup.lock"
if ! flock -n 9; then
	echo "another backup is using $DEST" >&2
	exit 1
fi

stage="$(mktemp -d "$DEST/.pending-XXXXXXXX")"
snapshot="$(date -u +%Y%m%dT%H%M%SZ)-${stage##*-}"
pending_link="$DEST/.latest-${stage##*-}"
trap 'rm -rf -- "$stage"; rm -f -- "$pending_link"' EXIT

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "backup started $started_at -> $DEST"

echo "dumping database"
docker compose exec -T db pg_dump \
	--username=filemonk --dbname=filemonk --format=custom \
	> "$stage/filemonk.dump"
db_done_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# The drill purges a file here to test the deletion grace period.
if [[ -n "${BACKUP_MIDPOINT_HOOK:-}" ]]; then
	echo "running BACKUP_MIDPOINT_HOOK"
	eval "$BACKUP_MIDPOINT_HOOK"
fi

# Refuse a backup that would copy a different location than the one FileMonk uses.
outside_local_volume="$(docker compose exec -T db psql -U filemonk -d filemonk -Atc \
	"SELECT EXISTS (SELECT 1 FROM storage_locations WHERE type = 'local'
	AND state = 'active' AND root <> '/var/lib/filemonk/files')")"
if [[ "$outside_local_volume" == t ]]; then
	echo "local storage must use the Compose volume at /var/lib/filemonk/files" >&2
	exit 1
fi
active_bucket="$(docker compose exec -T db psql -U filemonk -d filemonk -Atc \
	"SELECT bucket FROM storage_locations WHERE type = 's3' AND state = 'active'")"
if [[ -n "$active_bucket" && -n "${S3_BUCKET:-}" && "$active_bucket" != "$S3_BUCKET" ]]; then
	echo "S3_BUCKET does not match the active S3 bucket" >&2
	exit 1
fi

mkdir -p "$DEST/snapshots" "$stage/objects"
if [[ -n "$active_bucket" ]]; then
	# Keep the service environment unless the caller supplies an override.
	(
		overrides=()
		if [[ -n "${S3_ALIAS_URL:-}" ]]; then
			export AWS_ENDPOINT_URL="$S3_ALIAS_URL"
			overrides+=(-e AWS_ENDPOINT_URL)
		fi
		if [[ -n "${S3_ACCESS_KEY:-}" ]]; then
			export AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY"
			overrides+=(-e AWS_ACCESS_KEY_ID)
		fi
		if [[ -n "${S3_SECRET_KEY:-}" ]]; then
			export AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY"
			overrides+=(-e AWS_SECRET_ACCESS_KEY)
		fi
		echo "syncing S3 mirror"
		mkdir -p "$DEST/s3-mirror"
		docker compose run --rm --no-deps -T \
			--user "$(id -u):$(id -g)" "${overrides[@]}" \
			-v "$DEST/s3-mirror:/mirror" --entrypoint aws s3-init \
			s3 sync "s3://$active_bucket/" /mirror/ --delete --exact-timestamps --only-show-errors
	)
fi

# An immutable snapshot needs its own copy of each changed object. Linking to
# the previous snapshot (instead of the writable mirror) preserves old dumps
# when the next sync removes or replaces an object.
echo "snapshotting S3 and local objects"
docker compose run --rm --no-deps -T --user 0:0 \
	-v "$DEST:/backup" --entrypoint /bin/sh api -ec '
		previous=""
		if [ -d /backup/latest ]; then
			# rsync refuses symlinks owned by the host backup user.
			candidate="$(readlink -f /backup/latest)"
			case "$candidate" in
				/backup/snapshots/*) previous="$candidate" ;;
			esac
		fi
		copy_snapshot() {
			src="$1"
			name="$2"
			if [ -n "$previous" ] && [ -d "$previous/$name" ]; then
				set -- "--link-dest=$previous/$name"
			else
				set --
			fi
			rsync -a --chown="$owner" "$@" "$src/" "$stage/$name/"
		}
		stage="/backup/$1"
		owner="$2"
		if [ -n "$3" ]; then
			copy_snapshot /backup/s3-mirror objects
		fi
		copy_snapshot /var/lib/filemonk/files local
	' sh "$(basename "$stage")" "$(id -u):$(id -g)" "$active_bucket"

finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
cat > "$stage/manifest.txt" <<MANIFEST
started_at=$started_at
database_dumped_at=$db_done_at
finished_at=$finished_at
bucket=$active_bucket
objects=$(find "$stage/objects" -type f | wc -l)
local_objects=$(find "$stage/local" -type f | wc -l)
dump_bytes=$(stat -c%s "$stage/filemonk.dump")
MANIFEST

mv -- "$stage" "$DEST/snapshots/$snapshot"
ln -s "snapshots/$snapshot" "$pending_link"
mv -Tf -- "$pending_link" "$DEST/latest"

echo "backup finished $finished_at -> $DEST/snapshots/$snapshot"
cat "$DEST/latest/manifest.txt"
