#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  printf 'usage: %s <artifact-basename> <document-basename>\n' "$0" >&2
  exit 2
fi
artifact=$1
document=$2
[[ ${artifact} == "$(basename "${artifact}")" && -f ${artifact} && ! -L ${artifact} ]] || { printf 'SBOM artifact must be a local regular basename\n' >&2; exit 2; }
[[ ${document} == "$(basename "${document}")" && ${document} == "${artifact}.spdx.json" && ! -e ${document} ]] || { printf 'unsafe or existing SBOM document path\n' >&2; exit 2; }
if [[ ! ${SOURCE_DATE_EPOCH:-} =~ ^[0-9]+$ ]] || (( SOURCE_DATE_EPOCH <= 0 )); then
  printf 'SOURCE_DATE_EPOCH must be positive for reproducible SBOMs\n' >&2
  exit 2
fi
script_directory=$(cd "$(dirname "$0")" && pwd -P)
# shellcheck disable=SC1091
source "${script_directory}/common.sh"
barn_require_sha256_tool
for tool in jq syft; do
  command -v "${tool}" >/dev/null || { printf 'required SBOM tool is missing: %s\n' "${tool}" >&2; exit 3; }
done

created=$(barn_format_epoch "${SOURCE_DATE_EPOCH}")
artifact_sha=$(barn_sha256_file "${artifact}")
[[ ${artifact_sha} =~ ^[0-9a-f]{64}$ ]] || { printf 'invalid artifact SHA-256\n' >&2; exit 1; }

raw=${document}.raw
normalized=${document}.normalized
cleanup() {
  rm -f -- "${raw}" "${normalized}"
}
trap cleanup EXIT
SYFT_CHECK_FOR_APP_UPDATE=false syft scan "${artifact}" --output "spdx-json=${raw}" --enrich all >/dev/null
jq --arg namespace "https://github.com/pgsty/barn/sbom/${artifact}/${artifact_sha}" \
  --arg created "${created}" \
  '.documentNamespace = $namespace | .creationInfo.created = $created' \
  "${raw}" >"${normalized}"
mv "${normalized}" "${document}"
chmod 0644 "${document}"
