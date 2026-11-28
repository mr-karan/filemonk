#!/usr/bin/env bash
#
# Fill a local development stack with data that looks like a team using it.
#
# The default compose seed creates one administrator and nothing else, which is
# enough to prove the server starts and nothing else. Every screen that matters
# — the projects list sorted by how full things are, the audit search, the trash,
# a team's effective limits, a folder deep enough to need scrolling — is empty
# and therefore untested by eye until someone spends twenty minutes clicking.
#
# Everything here goes through the HTTP API, on purpose. A SQL fixture would be
# faster and would produce rows whose objects do not exist: files that list and
# will not download, checksums describing bytes nobody wrote, no audit history.
# Driving the real endpoints means the result is consistent because the
# application built it, and the script doubles as a broad smoke test — if
# seeding fails, something is actually broken.
#
# Meant for a fresh stack, and it tops up rather than duplicating if run again:
# people, teams, projects, folders and files are all looked up by name before
# being created. What it will not do is undo. Anything you have since deleted
# comes back on the next run, as a new row in a new folder — so a database that
# has been poked at by hand ends up with the seed's shape plus whatever you did
# to it, which is usually not what you wanted to look at.
#
# For the intended shape, start from nothing:
#
#   docker compose down -v && docker compose up -d && ./scripts/seed-dev.sh
#
# Usage:
#   ./scripts/seed-dev.sh [base-url]        # default http://localhost:8080

set -euo pipefail

APP="${1:-http://localhost:8080}"
ADMIN_EMAIL="${SEED_ADMIN_EMAIL:-admin@example.com}"
ADMIN_PASSWORD="${SEED_ADMIN_PASSWORD:-devpass123}"

say() { printf '\n\033[1m== %s\033[0m\n' "$1"; }
note() { printf '   %s\n' "$1"; }

need() { command -v "$1" >/dev/null || { echo "need $1 on PATH" >&2; exit 1; }; }
need curl
need python3

if ! curl -sf -o /dev/null "$APP/health"; then
	echo "no server at $APP — start it with 'docker compose up -d'" >&2
	exit 1
fi

# ── Plumbing ────────────────────────────────────────────────────────────────

jget() { python3 -c 'import sys,json;d=json.load(sys.stdin);
for k in sys.argv[1].split("."):
    d = d[int(k)] if k.isdigit() else d.get(k) if isinstance(d,dict) else None
    if d is None: break
print(d if d is not None else "")' "$1" 2>/dev/null || true; }

TOKEN=""
api() { # api METHOD PATH [JSON]
	local method="$1" path="$2" body="${3:-}"
	if [[ -n "$body" ]]; then
		curl -s -X "$method" "$APP$path" \
			-H "Authorization: Bearer $TOKEN" \
			-H 'Content-Type: application/json' \
			-H "Origin: $APP" \
			-d "$body"
	else
		curl -s -X "$method" "$APP$path" \
			-H "Authorization: Bearer $TOKEN" \
			-H "Origin: $APP"
	fi
}

login() {
	TOKEN="$(curl -s -X POST "$APP/api/v1/auth/login" \
		-H 'Content-Type: application/json' \
		-d "{\"email\":\"$ADMIN_EMAIL\",\"password\":\"$ADMIN_PASSWORD\"}" |
		jget data.access_token)"
	[[ -n "$TOKEN" ]] || { echo "could not sign in as $ADMIN_EMAIL" >&2; exit 1; }
}

# upload puts a file in through TUS, which is the path the browser uses. Doing
# it this way means the object, the checksum and the audit entry are all real.
upload() { # upload SLUG FOLDER_ID NAME CONTENT_FILE
	local slug="$1" folder="$2" name="$3" src="$4"
	local size meta loc
	size="$(wc -c < "$src")"

	# content_type travels with the upload, as a browser would send it. Without
	# it everything lands as application/octet-stream and the preview pane has to
	# fall back to sniffing the extension — which works, but means seeded data
	# does not exercise the same path real uploads take.
	meta="$(python3 -c "
import base64, mimetypes, sys
name, folder = sys.argv[1], sys.argv[2]
ctype = mimetypes.guess_type(name)[0] or 'application/octet-stream'
b = lambda v: base64.b64encode(v.encode()).decode()
print('filename ' + b(name) + ',folder_id ' + b(folder) + ',content_type ' + b(ctype))" "$name" "$folder")"

	loc="$(curl -s -D- -o /dev/null -X POST "$APP/api/v1/projects/$slug/upload/" \
		-H "Authorization: Bearer $TOKEN" -H "Tus-Resumable: 1.0.0" \
		-H "Upload-Length: $size" -H "Upload-Metadata: $meta" |
		grep -i '^location:' | tr -d '\r' | awk '{print $2}')"

	[[ -n "$loc" ]] || { echo "   upload of $name into $slug was refused" >&2; return 1; }

	curl -s -o /dev/null -D- -X PATCH "$APP$loc" \
		-H "Authorization: Bearer $TOKEN" -H "Tus-Resumable: 1.0.0" \
		-H "Upload-Offset: 0" -H "Content-Type: application/offset+octet-stream" \
		--data-binary "@$src" | grep -i '^x-file-id:' | tr -d '\r' | awk '{print $2}'
}

# Names in a folder are unique, so a second run would collide on every file.
# Skipping what is already there is what makes this script re-runnable rather
# than a thing you can only point at an empty database.
put() { # put SLUG FOLDER_ID NAME CONTENT_FILE
	local existing
	existing="$(api GET "/api/v1/projects/$1/folders/$2" | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
for fl in d.get('files') or []:
    if fl.get('name')==sys.argv[1]: print(fl['id']); break" "$3")"
	if [[ -n "$existing" ]]; then
		echo "$existing"
		return 0
	fi
	upload "$1" "$2" "$3" "$4"
}

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

login
note "signed in as $ADMIN_EMAIL"

# ── People ──────────────────────────────────────────────────────────────────
#
# Fictional, at example.com. Enough of them that the admin pages page, the
# member pickers need scrolling, and "who did this" in the audit log is a real
# question rather than one obvious answer.

say "people"

PEOPLE=(
	"arun.mehta@example.com|Arun Mehta"
	"bea.okafor@example.com|Bea Okafor"
	"chen.wei@example.com|Chen Wei"
	"dara.olsen@example.com|Dara Olsen"
	"emil.novak@example.com|Emil Novak"
	"fiona.ryan@example.com|Fiona Ryan"
	"gita.rao@example.com|Gita Rao"
	"hugo.lindqvist@example.com|Hugo Lindqvist"
	"ines.moreau@example.com|Ines Moreau"
	"jonas.weber@example.com|Jonas Weber"
	"kaya.tanaka@example.com|Kaya Tanaka"
	"luca.rossi@example.com|Luca Rossi"
	"maya.haddad@example.com|Maya Haddad"
	"noor.qureshi@example.com|Noor Qureshi"
	"omar.diallo@example.com|Omar Diallo"
	"petra.kovac@example.com|Petra Kovac"
	"quinn.abara@example.com|Quinn Abara"
	"rosa.delgado@example.com|Rosa Delgado"
)

declare -A USER_ID
for entry in "${PEOPLE[@]}"; do
	email="${entry%%|*}"; name="${entry##*|}"
	id="$(api POST /api/v1/users "{\"email\":\"$email\",\"name\":\"$name\"}" | jget data.user.id)"
	if [[ -z "$id" ]]; then
		# Already there from an earlier run: find them rather than fail.
		id="$(api GET "/api/v1/users/search?q=$email" | jget data.data.0.id)"
	fi
	[[ -n "$id" ]] || { echo "could not resolve $email — seeding would be half-done" >&2; exit 1; }
	USER_ID["$email"]="$id"
done
note "${#PEOPLE[@]} accounts (they have no password — they are directory entries, not sign-ins)"

# ── Teams ───────────────────────────────────────────────────────────────────
#
# With limits set, so the "effective limits" column on a project has something
# to inherit and the most-restrictive-wins rule is visible rather than theoretical.

say "teams"

declare -A TEAM_ID
make_team() { # make_team NAME DESCRIPTION QUOTA_BYTES MAXFILE_BYTES TTL_DAYS
	local name="$1" desc="$2" quota="$3" maxfile="$4" ttl="$5" id
	id="$(api POST /api/v1/groups "{\"name\":\"$name\",\"description\":\"$desc\"}" | jget data.id)"
	if [[ -z "$id" ]]; then
		id="$(api GET /api/v1/groups | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
for g in (d.get('data') if isinstance(d,dict) else d) or []:
    if g.get('name')==sys.argv[1]: print(g['id']); break" "$name")"
	fi
	TEAM_ID["$name"]="$id"
	[[ -n "$id" ]] || { echo "could not resolve team $name" >&2; exit 1; }
	api PUT "/api/v1/groups/$id/limits" \
		"{\"storage_quota_bytes\":$quota,\"max_file_size_bytes\":$maxfile,\"default_ttl_days\":$ttl}" >/dev/null
}

make_team "Engineering" "Builds and runs the product." $((60 * 1024 * 1024 * 1024)) $((2 * 1024 * 1024 * 1024)) 365
make_team "Design"      "Brand, product and marketing design." $((25 * 1024 * 1024 * 1024)) $((1024 * 1024 * 1024)) 730
make_team "Operations"  "Finance, people and everything else." $((10 * 1024 * 1024 * 1024)) $((512 * 1024 * 1024)) 1095
note "Engineering, Design, Operations — each with a quota, a file ceiling and a retention default"

add_to_team() { # add_to_team TEAM EMAIL
	local tid="${TEAM_ID[$1]}" uid="${USER_ID[$2]:-}"
	[[ -n "$tid" && -n "$uid" ]] || return 0
	api POST "/api/v1/groups/$tid/members" "{\"user_id\":\"$uid\"}" >/dev/null
}

for e in arun.mehta bea.okafor chen.wei dara.olsen emil.novak fiona.ryan gita.rao; do
	add_to_team Engineering "$e@example.com"
done
for e in hugo.lindqvist ines.moreau jonas.weber kaya.tanaka; do
	add_to_team Design "$e@example.com"
done
for e in luca.rossi maya.haddad noor.qureshi omar.diallo petra.kovac; do
	add_to_team Operations "$e@example.com"
done

# ── Content ─────────────────────────────────────────────────────────────────
#
# Real bytes of several kinds, because the preview pane, the icons and the
# range-request path all behave differently per type.

say "generating file content"
python3 - "$WORK" <<'PY'
import os, sys, zlib, struct, random
work = sys.argv[1]
random.seed(20260817)  # deterministic, so two runs produce the same bytes

def w(name, data):
    with open(os.path.join(work, name), "wb") as f:
        f.write(data if isinstance(data, bytes) else data.encode())

w("README.md", """# Onboarding

Everything a new joiner needs in their first week.

## Accounts
Ask your team lead for access to the shared drive and the deploy tooling.

## Where things live
- Contracts and invoices: Operations
- Brand assets: Design
- Runbooks and architecture: Engineering
""")

w("notes.txt", "\n".join(f"line {i}: a note somebody typed and forgot about" for i in range(400)))

w("headcount.csv", "team,name,role,start_date\n" + "\n".join(
    f"{t},Person {i},{r},2026-0{(i%9)+1}-1{i%9}"
    for i, (t, r) in enumerate([
        ("Engineering","Backend"),("Engineering","Frontend"),("Design","Product"),
        ("Operations","Finance"),("Engineering","SRE"),("Design","Brand"),
        ("Operations","People"),("Engineering","Data"),
    ] * 6)))

# A real PNG, built by hand so there is an image to preview without shipping a
# binary blob in the repository.
def png(w_, h, rgb):
    raw = b"".join(b"\x00" + bytes(rgb) * w_ for _ in range(h))
    def chunk(tag, data):
        c = tag + data
        return struct.pack(">I", len(data)) + c + struct.pack(">I", zlib.crc32(c) & 0xffffffff)
    return (b"\x89PNG\r\n\x1a\n"
            + chunk(b"IHDR", struct.pack(">IIBBBBB", w_, h, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw, 9))
            + chunk(b"IEND", b""))

w("logo.png", png(240, 120, (34, 87, 160)))
w("mockup.png", png(640, 400, (222, 118, 74)))

# A minimal but genuinely openable PDF.
pdf = b"""%PDF-1.4
1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj
2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj
3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 120]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj
4 0 obj<</Length 68>>stream
BT /F1 16 Tf 24 60 Td (FileMonk sample document) Tj ET
endstream endobj
5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj
trailer<</Root 1 0 R>>"""
w("agreement.pdf", pdf)

# Something big enough to exercise chunking and the progress bar.
w("dataset.bin", bytes(random.getrandbits(8) for _ in range(3 * 1024 * 1024)))
w("archive.bin", bytes(random.getrandbits(8) for _ in range(1200 * 1024)))
PY
note "markdown, text, csv, two pngs, a pdf, and two binaries (one 3 MiB)"

# ── Projects ────────────────────────────────────────────────────────────────

say "projects, folders and files"

make_project() { # make_project SLUG NAME DESC QUOTA_BYTES TEAM
	local slug="$1" name="$2" desc="$3" quota="$4" team="$5"
	# No storage_backend: it is an instance-wide setting and the API refuses a
	# per-project override. Sending "s3" here made this script fail outright on
	# any instance configured for local storage.
	local body="{\"name\":\"$name\",\"slug\":\"$slug\",\"description\":\"$desc\""
	[[ "$quota" != "-" ]] && body="$body,\"storage_quota_bytes\":$quota"
	body="$body}"
	api POST /api/v1/projects "$body" >/dev/null

	if [[ "$team" != "-" && -n "${TEAM_ID[$team]:-}" ]]; then
		local pid
		pid="$(api GET "/api/v1/projects/$slug" | jget data.id)"
		[[ -n "$pid" ]] && api POST "/api/v1/groups/${TEAM_ID[$team]}/projects" \
			"{\"project_id\":\"$pid\",\"role\":\"editor\"}" >/dev/null
		[[ -n "$pid" ]] && api PATCH "/api/v1/projects/$slug" \
			"{\"owner_group_id\":\"${TEAM_ID[$team]}\"}" >/dev/null
	fi
}

root_folder() {
	local id; id="$(api GET "/api/v1/projects/$1/folders" | jget data.id)"
	[[ -n "$id" ]] || { echo "   project $1 has no root folder — was it created?" >&2; exit 1; }
	echo "$id"
}

subfolder() { # subfolder SLUG PARENT_ID NAME [TTL_DAYS]
	local slug="$1" parent="$2" name="$3" ttl="${4:-}" id
	local body="{\"name\":\"$name\",\"parent_id\":\"$parent\""
	[[ -n "$ttl" ]] && body="$body,\"default_ttl_days\":$ttl"
	body="$body}"

	id="$(api POST "/api/v1/projects/$slug/folders" "$body" | jget data.id)"
	if [[ -z "$id" ]]; then
		# Already there from an earlier run. Find it by name under the same
		# parent rather than giving back an empty id, which every call below
		# would then quietly build on top of.
		id="$(api GET "/api/v1/projects/$slug/folders/$parent" | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
for fo in d.get('folders') or []:
    if fo.get('name')==sys.argv[1]: print(fo['id']); break" "$name")"
	fi
	[[ -n "$id" ]] || { echo "   could not create or find folder $name in $slug" >&2; exit 1; }
	echo "$id"
}

# Members are added by email, which is what the endpoint takes — the user id is
# not accepted and a request carrying one is rejected without changing anything.
member() { # member SLUG EMAIL ROLE
	local out
	out="$(api POST "/api/v1/projects/$1/members" "{\"email\":\"$2\",\"role\":\"$3\"}")"
	case "$out" in
		*'"error"'*already*|*'"error"'*exists*) : ;;   # already a member, from an earlier run
		*'"error"'*) echo "   could not add $2 to $1: $out" >&2 ;;
	esac
}

# Deliberately near its quota, so the projects page has something at the top of
# "fullest first" and the storage bar is not uniformly empty.
make_project "platform"  "Platform"          "Services, infrastructure and runbooks." $((8 * 1024 * 1024))  Engineering
make_project "brand"     "Brand"             "Logos, type and the things marketing asks for." $((2 * 1024 * 1024 * 1024)) Design
make_project "finance"   "Finance"           "Invoices, contracts and board material."        $((1024 * 1024 * 1024))     Operations
make_project "handbook"  "Company Handbook"  "Policies everyone is supposed to have read."    -                           -
make_project "archive"   "Archive 2025"      "Kept because deleting it is somebody else's decision." $((512 * 1024 * 1024)) Operations

member platform arun.mehta@example.com admin
member platform bea.okafor@example.com editor
member platform chen.wei@example.com editor
member platform dara.olsen@example.com viewer
member brand hugo.lindqvist@example.com admin
member brand ines.moreau@example.com editor
member brand jonas.weber@example.com viewer
member finance luca.rossi@example.com admin
member finance maya.haddad@example.com editor
member handbook noor.qureshi@example.com viewer
member handbook omar.diallo@example.com viewer

fill_platform() {
	local root; root="$(root_folder platform)"
	local docs runbooks arch
	docs="$(subfolder platform "$root" "Documentation")"
	runbooks="$(subfolder platform "$docs" "Runbooks")"
	arch="$(subfolder platform "$docs" "Architecture")"
	# A folder that expires its contents, so retention is visible somewhere.
	local scratch; scratch="$(subfolder platform "$root" "Scratch" 7)"

	put platform "$root" "README.md" "$WORK/README.md" >/dev/null
	put platform "$runbooks" "incident-response.md" "$WORK/README.md" >/dev/null
	put platform "$runbooks" "on-call-notes.txt" "$WORK/notes.txt" >/dev/null
	put platform "$arch" "storage-design.md" "$WORK/README.md" >/dev/null
	put platform "$scratch" "throwaway.txt" "$WORK/notes.txt" >/dev/null
	put platform "$root" "dataset.bin" "$WORK/dataset.bin" >/dev/null
}

fill_brand() {
	local root; root="$(root_folder brand)"
	local logos mocks
	logos="$(subfolder brand "$root" "Logos")"
	mocks="$(subfolder brand "$root" "Mockups")"
	put brand "$logos" "logo.png" "$WORK/logo.png" >/dev/null
	put brand "$logos" "logo-dark.png" "$WORK/logo.png" >/dev/null
	put brand "$mocks" "homepage-v3.png" "$WORK/mockup.png" >/dev/null
	put brand "$root" "brand-guidelines.pdf" "$WORK/agreement.pdf" >/dev/null
}

fill_finance() {
	local root; root="$(root_folder finance)"
	local contracts y2026
	contracts="$(subfolder finance "$root" "Contracts")"
	y2026="$(subfolder finance "$contracts" "2026")"
	put finance "$y2026" "vendor-agreement.pdf" "$WORK/agreement.pdf" >/dev/null
	put finance "$root" "headcount.csv" "$WORK/headcount.csv" >/dev/null
	put finance "$root" "board-pack.pdf" "$WORK/agreement.pdf" >/dev/null
}

fill_handbook() {
	local root; root="$(root_folder handbook)"
	put handbook "$root" "handbook.md" "$WORK/README.md" >/dev/null
	put handbook "$root" "expenses-policy.md" "$WORK/README.md" >/dev/null
}

fill_archive() {
	local root; root="$(root_folder archive)"
	local old; old="$(subfolder archive "$root" "Q4")"
	put archive "$old" "archive.bin" "$WORK/archive.bin" >/dev/null
	put archive "$old" "old-notes.txt" "$WORK/notes.txt" >/dev/null
}

fill_platform; note "platform: nested docs, an expiring Scratch folder, a 3 MiB binary"
fill_brand;    note "brand: images and a pdf"
fill_finance;  note "finance: contracts nested two deep"
fill_handbook; note "handbook: no team, no quota — the simple case"
fill_archive;  note "archive: the project nobody touches"

# ── Sharing ─────────────────────────────────────────────────────────────────

say "shares"

share_link() { # share_link SLUG RESOURCE_TYPE RESOURCE_ID [PASSWORD]
	local body="{\"resource_type\":\"$2\",\"resource_id\":\"$3\""
	[[ -n "${4:-}" ]] && body="$body,\"password\":\"$4\""
	body="$body}"
	api POST "/api/v1/projects/$1/share-links" "$body" | jget data.token
}

# Links are not idempotent — each call mints a new token — so only create them
# when a project has none. Re-running otherwise leaves a pile of live public
# URLs nobody meant to hand out.
link_count() { api GET "/api/v1/projects/$1/share-links" | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
print(len(d.get('data') if isinstance(d,dict) else d or []))" 2>/dev/null || echo 0; }

BRAND_ROOT="$(root_folder brand)"
HANDBOOK_ROOT="$(root_folder handbook)"
HANDBOOK_FILE="$(api GET "/api/v1/projects/handbook/folders/$HANDBOOK_ROOT" | jget data.files.0.id)"

if [[ -n "$HANDBOOK_FILE" && "$(link_count handbook)" == "0" ]]; then
	t1="$(share_link handbook file "$HANDBOOK_FILE")"
	t2="$(share_link handbook file "$HANDBOOK_FILE" "correct-horse-battery")"
	[[ -n "$t1" ]] && note "open link:      $APP/s/$t1"
	[[ -n "$t2" ]] && note "password link:  $APP/s/$t2  (correct-horse-battery)"
fi
[[ -n "$BRAND_ROOT" && "$(link_count brand)" == "0" ]] && {
	t3="$(share_link brand folder "$BRAND_ROOT")"
	[[ -n "$t3" ]] && note "folder link:    $APP/s/$t3"
}

# Grants to named people, which is the half of sharing that is not a public URL.
grant() { # grant SLUG RESOURCE_TYPE RESOURCE_ID EMAIL ROLE
	local uid="${USER_ID[$4]:-}"
	[[ -n "$uid" ]] || return 0
	api POST "/api/v1/projects/$1/shares" \
		"{\"resource_type\":\"$2\",\"resource_id\":\"$3\",\"subjects\":[{\"type\":\"user\",\"id\":\"$uid\"}],\"role\":\"$5\"}" >/dev/null
}
[[ -n "$BRAND_ROOT" ]] && grant brand folder "$BRAND_ROOT" gita.rao@example.com viewer
[[ -n "$HANDBOOK_ROOT" ]] && grant handbook folder "$HANDBOOK_ROOT" quinn.abara@example.com editor

# ── Trash ───────────────────────────────────────────────────────────────────
#
# Deleted rather than inserted as trashed, so the entries carry a real deleter,
# a real original path and a real object behind them.

say "trash"

ARCH_ROOT="$(root_folder archive)"
ARCH_FILE="$(api GET "/api/v1/projects/archive/folders/$ARCH_ROOT" | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
fs=d.get('folders') or []
print(fs[0]['id'] if fs else '')")"

PLAT_ROOT="$(root_folder platform)"
PLAT_FILE="$(api GET "/api/v1/projects/platform/folders/$PLAT_ROOT" | jget data.files.0.id)"

trash_count() { api GET "/api/v1/projects/$1/trash" | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data')
print(len(d or []))" 2>/dev/null || echo 0; }

if [[ "$(trash_count platform)" == "0" && -n "$PLAT_FILE" ]]; then
	api DELETE "/api/v1/projects/platform/files/$PLAT_FILE" >/dev/null
fi
if [[ "$(trash_count archive)" == "0" && -n "$ARCH_FILE" ]]; then
	api DELETE "/api/v1/projects/archive/folders/$ARCH_FILE" >/dev/null
fi
note "one file and one folder deleted — restorable until retention passes"

# ── Summary ─────────────────────────────────────────────────────────────────

say "seeded"
api GET /api/v1/projects | python3 -c "
import sys,json
d=json.load(sys.stdin).get('data') or {}
ps=d.get('data') if isinstance(d,dict) else d
for p in (ps or []):
    print('   %-10s %s' % (p.get('slug',''), p.get('name','')))
" 2>/dev/null || true

cat <<EOF

   Sign in at $APP as $ADMIN_EMAIL / $ADMIN_PASSWORD

   The other accounts have no password on purpose — they exist so member lists,
   the audit log and the share pickers have real people in them. Give one a
   password if you need to sign in as them:

     docker compose run --rm -e FILEMONK_ADMIN_PASSWORD=devpass123 seed \\
       -create-admin arun.mehta@example.com -admin-name "Arun Mehta" -admin=false

EOF
