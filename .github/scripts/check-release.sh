#!/usr/bin/env bash
# Checks that the working tree can be released as one version: CHANGELOG.md has a section for it, and every adapter
# that requires the root module requires that version. Users of an adapter get the required version, because a
# `replace` directive applies only inside this repository.
#
#   .github/scripts/check-release.sh <version without v>
set -euo pipefail

version=${1:?usage: check-release.sh <version>}
cd "$(dirname "$0")/../.."
fail() { echo "::error::$1"; exit 1; }

[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || fail "$version is not a semantic version"
.github/scripts/release-notes.sh "$version" >/dev/null || fail "CHANGELOG.md has no section for $version"
for mod in adapters/*/go.mod; do
  required=$(go mod edit -json "$mod" |
    jq -r '.Require[]? | select(.Path == "github.com/descoped/agent-loops") | .Version')
  [ -z "$required" ] || [ "$required" = "v$version" ] || fail "$mod requires agent-loops $required, not v$version"
done
echo "v$version: the changelog and the adapter modules are ready"
