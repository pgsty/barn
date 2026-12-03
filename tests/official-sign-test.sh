#!/usr/bin/env bash
set -euo pipefail

if [[ $(openssl list -signature-algorithms 2>/dev/null) != *ML-DSA-87* ]]; then
  echo 'SKIP official signing interop: OpenSSL with ML-DSA support required'
  exit 0
fi

root=$(cd "$(dirname "$0")/.." && pwd -P)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
umask 077
mkdir -p packaging internal/image
cp "$root/packaging/official-sign.sh" packaging/
printf 'fixture\n' >catalog.json
cp catalog.json checksums.txt

for algorithm in ML-DSA-87 ML-DSA-65; do
  openssl genpkey -algorithm "$algorithm" -out key.pem
  openssl pkey -in key.pem -pubout -out internal/image/official-key.pem
  openssl pkeyutl -sign -rawin -inkey key.pem -pkeyopt context-string:barn/release/v1 \
    -in checksums.txt -out checksums.txt.sig
  if [[ $algorithm == ML-DSA-87 ]]; then
    packaging/official-sign.sh verify checksums.txt >/dev/null
    cp checksums.txt.sig catalog.json.sig
    if packaging/official-sign.sh verify catalog.json >/dev/null 2>&1; then
      echo 'catalog accepted a release signature' >&2; exit 1
    fi
    packaging/official-sign.sh sign catalog.json key.pem >/dev/null
    packaging/official-sign.sh verify catalog.json >/dev/null
  elif packaging/official-sign.sh verify checksums.txt >/dev/null 2>&1 ||
       packaging/official-sign.sh sign catalog.json key.pem >/dev/null 2>&1; then
    echo 'official signing accepted ML-DSA-65' >&2; exit 1
  fi
done
echo 'official ML-DSA-87 signing, verification and separate manifest contexts passed'
