#!/usr/bin/env bash
# Prepare the three files uploaded when an unsigned CI draft is finalized.
set -euo pipefail
[[ $# == 3 ]] || { echo "usage: $0 release-directory private-key new-output-directory" >&2; exit 2; }
scripts=$(cd "$(dirname "$0")" && pwd -P)
source "$scripts/common.sh"
release=$(cd "$1" && pwd -P)
output=$3
[[ ! -e $output && ! -L $output ]] || { echo "output already exists: $output" >&2; exit 1; }
# Check the reviewed assets before creating output, including when it is nested.
checksums=$(barn_release_checksums "$release")
printf '%s\n' "$checksums" | cmp - "$release/checksums.txt"
staging=$(mktemp -d "$(dirname "$output")/.barn-sign.XXXXXX")
trap 'rm -rf -- "$staging"' EXIT

jq -e 'select(.schema == 1 and (.signed | type) == "boolean") | .signed = true' \
  "$release/release.json" >"$staging/release.json"
digest=$(barn_sha256_file "$staging/release.json")
awk -v digest="$digest" '$2 == "release.json" {$0 = digest "  release.json"; found++} {print}
  END {if (found != 1) exit 1}' <<<"$checksums" | LC_ALL=C sort >"$staging/checksums.txt"
"$scripts/official-sign.sh" sign "$staging/checksums.txt" "$2"
mv -- "$staging" "$output"
