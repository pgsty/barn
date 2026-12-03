#!/usr/bin/env bash

# Shared portable shell helpers for Barn build, packaging, and verification
# scripts. Standalone user-downloaded scripts (packaging/install.sh) remain
# self-contained and do not source this file.

barn_format_epoch() {
  local epoch=$1
  if date -u -d "@${epoch}" +%Y-%m-%dT%H:%M:%SZ >/dev/null 2>&1; then
    date -u -d "@${epoch}" +%Y-%m-%dT%H:%M:%SZ
  else
    date -u -r "${epoch}" +%Y-%m-%dT%H:%M:%SZ
  fi
}

barn_require_sha256_tool() {
  if command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1; then
    return 0
  fi
  printf 'required checksum tool is missing: sha256sum or shasum\n' >&2
  return 3
}

barn_sha256_file() {
  local path=$1
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -- "${path}" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 -- "${path}" | awk '{print $1}'
  else
    printf 'required checksum tool is missing: sha256sum or shasum\n' >&2
    return 3
  fi
}

barn_verify_sha256_manifest() {
  local manifest=$1
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c -- "${manifest}"
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 -c -- "${manifest}"
  else
    printf 'required checksum tool is missing: sha256sum or shasum\n' >&2
    return 3
  fi
}

# Print the SHA-256 manifest of an assembled release directory, in its 1.x format.
barn_release_checksums() (
  set -euo pipefail
  cd "$1"
  shopt -s dotglob nullglob
  for file in *; do
    case $file in checksums.txt|checksums.txt.sig) continue ;; esac
    [[ -f $file && ! -L $file && $file =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ ]] || {
      echo "invalid release asset: $file" >&2; exit 1;
    }
    shasum -a 256 -- "$file" || exit 1
  done | LC_ALL=C sort
)

barn_file_mode() {
  if stat -c '%a' "$1" >/dev/null 2>&1; then
    stat -c '%a' "$1"
  else
    stat -f '%Lp' "$1"
  fi
}

barn_file_mtime() {
  if stat -c '%Y' "$1" >/dev/null 2>&1; then
    stat -c '%Y' "$1"
  else
    stat -f '%m' "$1"
  fi
}
