#!/usr/bin/env bash
# Publish the signed assets actually attached to the Barn draft.
set -euo pipefail
cd "$(dirname "$0")/.."
source packaging/semver.sh
source packaging/common.sh
tag=${1:-}
version=${tag#v}
[[ ${tag} == v* ]] && barn_is_semver "${version}" || { echo 'RELEASE_TAG must be v<version>' >&2; exit 2; }

draft_assets() {
  gh release view "${tag}" --repo pgsty/barn --json tagName,isDraft,assets |
    jq -cer --arg tag "${tag}" 'select(.isDraft and .tagName == $tag) |
      [.assets[] | {id,name,size,digest,updatedAt}] | sort_by(.name)'
}
before=$(draft_assets)
temporary=$(mktemp -d)
trap 'rm -rf -- "${temporary}"' EXIT
gh release download "${tag}" --repo pgsty/barn --dir "${temporary}"
./packaging/official-sign.sh verify "${temporary}/checksums.txt"
barn_release_checksums "${temporary}" | cmp - "${temporary}/checksums.txt"
jq -e --arg version "${version}" '.schema == 1 and .version == $version and .signed == true' "${temporary}/release.json" >/dev/null

# Include every supported platform and its SPDX document, even if a draft
# manifest was assembled with a whole platform missing.
for arch in amd64 arm64; do
  for suffix in darwin_${arch}.tar.gz linux_${arch}.tar.gz linux_${arch}.deb linux_${arch}.rpm; do
    asset="${temporary}/barn_${version}_${suffix}"
    [[ -f ${asset} && -f ${asset}.spdx.json ]] || { echo "missing release asset or SBOM: ${suffix}" >&2; exit 1; }
  done
done
[[ -f ${temporary}/install.sh && -f ${temporary}/barn.rb ]] || { echo 'missing installer or formula' >&2; exit 1; }
after=$(draft_assets)
[[ ${before} == "${after}" ]] || { echo 'draft changed during verification; retry' >&2; exit 1; }
gh release edit "${tag}" --repo pgsty/barn --draft=false
