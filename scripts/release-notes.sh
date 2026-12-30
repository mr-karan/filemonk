#!/usr/bin/env bash
# Prints a tag's CHANGELOG.md section for its GitHub release. GitHub shows each
# newline in release notes as a line break, so wrapped lines are joined.
set -euo pipefail

tag=${1:?usage: scripts/release-notes.sh TAG}
awk -v tag="$tag" '
  function flush() { if (line != "") print line; line = "" }
  /^## / { if (found) exit; found = ($2 == tag); next }
  !found { next }
  /^[[:space:]]*```/ { flush(); print; code = !code; next }
  code { print; next }
  /^[[:space:]]*$/ { flush(); if (content) print ""; next }
  { content = 1 }
  /^#/ || /^[[:space:]]*[|]/ { flush(); print; next }
  line == "" || /^[[:space:]]*([-*]|[0-9]+\.) / { flush(); line = $0; next }
  { sub(/^[[:space:]]+/, ""); line = line " " $0 }
  END { flush(); exit !content }
' "$(dirname "$0")/../CHANGELOG.md" || {
  echo "CHANGELOG.md has no notes for $tag" >&2
  exit 1
}
