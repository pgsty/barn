#!/usr/bin/env bash
# Sign or verify an official Barn manifest with OpenSSL 3.5 or newer.
set -euo pipefail
usage() { echo "usage: $0 sign FILE PRIVATE.pem | verify FILE" >&2; exit 2; }
action=${1:-}
file=${2:-}
case ${file##*/} in
  catalog.json) context=barn/catalog/v1 ;;
  checksums.txt) context=barn/release/v1 ;;
  *) usage ;;
esac
repo=$(cd "$(dirname "$0")/.." && pwd -P)
public_key="$repo/internal/image/official-key.pem"
args=(-rawin -in "$file" -pkeyopt "context-string:$context")
verify() {
  # pkeyutl selects its algorithm from the PEM. An ML-DSA SubjectPublicKeyInfo
  # contains one algorithm OID and has no algorithm parameters (RFC 9881).
  local algorithm
  algorithm=$(openssl asn1parse -in "$public_key" | sed -n '/prim: OBJECT/s/.*://p') || return 1
  case $algorithm in
    ML-DSA-87|id-ml-dsa-87|2.16.840.1.101.3.4.3.19) ;;
    *) echo "official public key must be ML-DSA-87" >&2; return 1 ;;
  esac
  openssl pkeyutl -verify "${args[@]}" -pubin -inkey "$public_key" -sigfile "$1"
}
case $action in
  sign)
    [[ $# == 3 ]] || usage
    temporary=$(mktemp "$file.sig.XXXXXX")
    trap 'rm -f -- "$temporary"' EXIT
    openssl pkeyutl -sign "${args[@]}" -inkey "$3" -out "$temporary"
    verify "$temporary"
    chmod 0644 "$temporary"
    mv -f -- "$temporary" "$file.sig"
    ;;
  verify)
    [[ $# == 2 ]] || usage
    verify "$file.sig"
    ;;
  *) usage ;;
esac
