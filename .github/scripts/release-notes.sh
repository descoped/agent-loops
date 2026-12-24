#!/bin/sh
# Prints the section of one version in CHANGELOG.md, without its heading: the notes of the GitHub release.
#
#   .github/scripts/release-notes.sh <version> [changelog]
#
# A wrapped paragraph or list item becomes one line, because GitHub shows a line break in release notes as written.
# It fails when the changelog has no such section, an empty one, or one with a code block that is not closed.
set -eu

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
  echo "usage: release-notes.sh <version> [changelog]" >&2
  exit 2
fi
changelog=${2:-$(dirname "$0")/../../CHANGELOG.md}

awk -v heading="## [$1]" '
  function flush() { if (text != "") print text; text = "" }
  { sub(/\r$/, "") }
  !fence && /^## / { flush(); inside = (index($0, heading) == 1); next }
  !inside || (!seen && !/[^ \t]/) { next }
  { seen = 1 }
  /^```/ { flush(); fence = !fence; print; next }
  fence { print; next }
  /^[ \t]*$/ { flush(); print ""; next }
  /^[#|]/ { flush(); print; next }
  /^ *([-*]|[0-9]+\.) / { flush(); text = $0; next }
  { line = $0; if (text != "") { sub(/^ +/, "", line); text = text " " line } else text = line }
  END { flush(); exit !seen || fence }
' "$changelog" || {
  echo "release-notes: no text for version $1 in $changelog, or a code block that is not closed" >&2
  exit 1
}
