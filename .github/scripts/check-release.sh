#!/usr/bin/env bash
# Checks that the working tree can be released as one version: CHANGELOG.md has a section for it, every adapter that
# requires the root module requires that version, and the version strings in the code and its documentation are the
# same. Users of an adapter get the required version, because a `replace` directive applies only inside this repository.
#
#   .github/scripts/check-release.sh [version without v]   (default: the newest version in CHANGELOG.md)
set -euo pipefail

cd "$(dirname "$0")/../.."
version=${1-$(sed -n '/^## \[[0-9]/{s/^## \[\([^]]*\)\].*/\1/p;q;}' CHANGELOG.md)}
fail() { echo "::error::$1"; exit 1; }

[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || fail "$version is not a semantic version"
.github/scripts/release-notes.sh "$version" >/dev/null || fail "CHANGELOG.md has no section for $version"
for mod in adapters/*/go.mod; do
  required=$(go mod edit -json "$mod" |
    jq -r '.Require[]? | select(.Path == "github.com/descoped/agent-loops") | .Version')
  [ -z "$required" ] || [ "$required" = "v$version" ] || fail "$mod requires agent-loops $required, not v$version"
done
# check_string <file> <text before the quoted version>: a missing string fails too, so a rename cannot skip the check.
check_string() {
  local found
  found=$(sed -n "s/.*$2\"\([^\"]*\)\".*/\1/p" "$1")
  [ "$found" = "$version" ] || fail "$1 has version ${found:-(not found)}, not $version"
}
check_string adapters/otel/otel.go 'Version = '
check_string plugin/mcp/client.go 'DefaultClientVersion = '
check_string docs/guide/plugins.md '`WithClientInfo(name, ver)` | `"agent-loops"`, `'
echo "v$version: the changelog, the adapter modules and the version strings are ready"
