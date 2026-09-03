#!/usr/bin/env bash
#
# Prove a backup can be restored, and measure what it costs.
#
# A backup nobody has restored is a hope, not a plan. This runs the whole loop
# against a throwaway stack — seed known data, back it up, write more, destroy
# everything, restore, and check what came back — and reports two numbers:
#
#   RPO, the recovery point: what was lost. Anything written after the backup
#        started is gone, and the interesting part is whether the two halves
#        disagree about it — a file row whose object is missing is a file that
#        lists and will not open, which is worse than one simply absent.
#
#   RTO, the recovery time: how long from "restore this" to "it serves files".
#
# DESTRUCTIVE. It removes containers and volumes for the compose project it is
# pointed at. It refuses to run against anything but a throwaway project name
# unless FILEMONK_DRILL_FORCE=1 is set, because the failure mode of getting
# that wrong is the thing this script exists to protect against.

set -euo pipefail

PROJECT="${COMPOSE_PROJECT_NAME:-filemonk-drill}"
WORK="${1:-/tmp/filemonk-drill}"

if [[ "$PROJECT" != *drill* && "${FILEMONK_DRILL_FORCE:-0}" != "1" ]]; then
	cat >&2 <<EOF
refusing to run against compose project "$PROJECT".

This deletes containers and volumes. Point it at a throwaway stack:

    COMPOSE_PROJECT_NAME=filemonk-drill $0

or set FILEMONK_DRILL_FORCE=1 if you really mean this one.
EOF
	exit 2
fi

export COMPOSE_PROJECT_NAME="$PROJECT"

# Ports are shifted so this can run beside a live stack. A drill that requires
# an outage is a drill that gets skipped.
export COMPOSE_FILE="docker-compose.yml:docker-compose.drill.yml"

APP="http://localhost:8090"

say() { printf '\n=== %s ===\n' "$1"; }

# Anything left by an older run may be owned by root; clearing it through a
# container avoids needing sudo here.
docker run --rm -v "$WORK:/w" alpine sh -c 'rm -rf /w/* /w/.[!.]* 2>/dev/null' >/dev/null 2>&1 || true
mkdir -p "$WORK"

say "bringing up a clean stack ($PROJECT)"
docker compose down -v >/dev/null 2>&1 || true

# --build, always. Without it compose reuses whatever image happens to exist,
# and this drill spent two runs validating a binary from the day before —
# reporting a pass and then a failure that both described code that was no
# longer the code. A drill that silently tests a stale image is the same kind of
# lie as a backup that reports success over an empty directory.
docker compose up -d --build >/dev/null
until curl -sf -o /dev/null "$APP/health"; do sleep 2; done

login() {
	curl -s -X POST "$APP/api/v1/auth/login" \
		-H 'Content-Type: application/json' \
		-d '{"email":"admin@example.com","password":"devpass123"}' |
		python3 -c 'import sys,json; print(json.load(sys.stdin)["data"]["access_token"])'
}

# Upload through the real TUS path, so what is backed up is what the
# application actually writes rather than something this script invented.
upload() {
	local token="$1" slug="$2" name="$3" body="$4"
	local folder meta loc

	folder="$(curl -s "$APP/api/v1/projects/$slug/folders" \
		-H "Authorization: Bearer $token" |
		python3 -c 'import sys,json; print(json.load(sys.stdin)["data"]["id"])')"

	meta="$(python3 -c "
import base64
print('filename ' + base64.b64encode(b'$name').decode() + ',folder_id ' + base64.b64encode(b'$folder').decode())
")"

	loc="$(curl -s -D- -o /dev/null -X POST "$APP/api/v1/projects/$slug/upload" \
		-H "Authorization: Bearer $token" -H "Tus-Resumable: 1.0.0" \
		-H "Upload-Length: ${#body}" -H "Upload-Metadata: $meta" |
		grep -i '^location:' | tr -d '\r' | awk '{print $2}')"

	printf '%s' "$body" | curl -s -o /dev/null -X PATCH "$APP$loc" \
		-H "Authorization: Bearer $token" -H "Tus-Resumable: 1.0.0" \
		-H "Upload-Offset: 0" -H "Content-Type: application/offset+octet-stream" \
		--data-binary @-
}

TOKEN="$(login)"

# Asked in several places, before and after the restore.
file_id() {
	docker compose exec -T db psql -U filemonk -d filemonk -t -A -c \
		"SELECT id FROM files WHERE name = '$1' LIMIT 1" 2>/dev/null | tr -d '\r'
}

say "seeding data that must survive"
curl -s -X POST "$APP/api/v1/projects" \
	-H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
	-d '{"name":"Drill","slug":"drill"}' >/dev/null

for i in 1 2 3; do
	upload "$TOKEN" drill "before-$i.txt" "contents of before-$i"
done

# Deleting inside the backup window is the case this drill used to be blind to.
#
# The backup dumps the database and then copies objects. That order protects
# additions: an object written after the dump is invisible to the restored
# database, a leak the reconciler reports. It does nothing for deletions — an
# object removed while the copy is running was in the dump and is missing from
# the copy, so the restore hands back a file that lists and will not open. The
# drill kept passing because it only ever added.
#
# So before-3.txt is deleted and purged from inside the window, through the
# hook backup.sh fires between the dump and the mirror. Doing it after the
# script returned would prove nothing: the mirror would already have copied the
# object. Its bytes must still reach the backup, because deletion is queued and
# the object is held for repository.ObjectDeletionGrace.
delete_during_window() {
	local id
	id="$(file_id "before-3.txt")"
	if [[ -z "$id" ]]; then
		echo "  WARNING: could not find before-3.txt to delete" >&2
		return
	fi
	curl -s -X DELETE "$APP/api/v1/projects/drill/files/$id" \
		-H "Authorization: Bearer $TOKEN" >/dev/null
	curl -s -X DELETE "$APP/api/v1/projects/drill/trash/$id" \
		-H "Authorization: Bearer $TOKEN" >/dev/null
	echo "  deleted and purged before-3.txt mid-backup"
}
export -f delete_during_window file_id
export APP TOKEN

say "backing up"
backup_started="$(date +%s)"
BACKUP_MIDPOINT_HOOK="delete_during_window" ./scripts/backup.sh "$WORK/backup"
backup_finished="$(date +%s)"

# Written after the backup began. These are expected to be lost — the point is
# to find out HOW, because a row without its object is a worse outcome than a
# clean absence.
say "writing data during the gap (expected to be lost)"
for i in 1 2; do
	upload "$TOKEN" drill "during-$i.txt" "contents of during-$i"
done


say "destroying everything"
docker compose down -v >/dev/null

say "restoring"
restore_started="$(date +%s)"

docker compose up -d db minio >/dev/null
until docker compose exec -T db pg_isready -U filemonk -d filemonk >/dev/null 2>&1; do sleep 1; done

# Two -c flags rather than one string with both statements: psql wraps a
# multi-command string in an implicit transaction, and DROP DATABASE cannot run
# inside one.
docker compose exec -T db psql -U filemonk -d postgres \
	-c 'DROP DATABASE IF EXISTS filemonk' \
	-c 'CREATE DATABASE filemonk' >/dev/null

docker compose exec -T db pg_restore --username=filemonk --dbname=filemonk --clean --if-exists \
	< "$WORK/backup/filemonk.dump" >/dev/null 2>&1 || true

docker compose run --rm -T -e MC_CONFIG_DIR=/tmp/.mc --entrypoint sh minio-init -c "
	mc alias set dst http://minio:9000 filemonk devpassword >/dev/null &&
	mc mb --ignore-existing dst/filemonk >/dev/null
" >/dev/null

# Mount the backup rather than piping an archive in: the mc image is minimal
# and has no tar, which surfaces as an exit 127 from inside the container with
# nothing said about why.
if [[ -d "$WORK/backup/objects" ]]; then
	docker compose run --rm -T \
		-e MC_CONFIG_DIR=/tmp/.mc \
		-v "$WORK/backup/objects:/restore:ro" \
		--entrypoint sh minio-init -c "
		mc alias set dst http://minio:9000 filemonk devpassword >/dev/null &&
		mc mirror --overwrite --quiet /restore dst/filemonk
	" >/dev/null
fi

docker compose up -d --build >/dev/null
until curl -sf -o /dev/null "$APP/health"; do sleep 2; done
restore_finished="$(date +%s)"

say "verifying"
TOKEN="$(login)"

survived=0
missing=0
unreadable=0

# before-3.txt was deleted and purged after the dump, so the restored database
# still has its row. If the object was removed before the copy ran, this is the
# file that lists and will not open — which is the whole point of checking.
for i in 1 2 3; do
	id="$(file_id "before-$i.txt")"

	if [[ -z "$id" ]]; then
		missing=$((missing + 1))
		echo "  before-$i.txt: row missing"
		continue
	fi

	code="$(curl -sL -o /dev/null -w '%{http_code}' \
		"$APP/api/v1/projects/drill/files/$id/download" \
		-H "Authorization: Bearer $TOKEN")"

	if [[ "$code" == "200" ]]; then
		survived=$((survived + 1))
		echo "  before-$i.txt: restored and downloadable"
	else
		unreadable=$((unreadable + 1))
		echo "  before-$i.txt: LISTED BUT NOT DOWNLOADABLE (http $code)"
	fi
done

# The gap files should be absent from BOTH halves. A row without an object is
# the failure the backup ordering is designed to avoid, so it is reported
# loudly rather than counted as an acceptable loss.
gap_rows=0
for i in 1 2; do
	id="$(file_id "during-$i.txt")"
	[[ -n "$id" ]] && gap_rows=$((gap_rows + 1))
done

say "result"
cat <<EOF
RPO — recovery point
  backup window          : $((backup_finished - backup_started))s
  files written before   : 3
  restored and readable  : $survived
  rows without objects   : $unreadable   (must be 0)
  lost in the gap        : 2 files written during the backup
  gap rows left behind   : $gap_rows   (must be 0 — a row without bytes is worse than nothing)
  deleted during window  : 1 (before-3.txt, purged between dump and copy)
                           it must still restore: deletion is queued, and the
                           bytes are held past the length of any backup

RTO — recovery time
  destroy to serving     : $((restore_finished - restore_started))s
EOF

if [[ "$survived" -ne 3 || "$unreadable" -ne 0 || "$gap_rows" -ne 0 ]]; then
	echo
	echo "DRILL FAILED"
	exit 1
fi

echo
echo "DRILL PASSED"
