# Compare just the algorithm and key, ignoring optional public key comments.
expected_key=$(printf '%s\n' "$expected_key" | awk '{print $1, $2}')
matches_key() {
  test -f "$1" && test ! -L "$1" && test -n "$expected_key" &&
    test "$(ssh-keygen -y -P '' -f "$1" | awk '{print $1, $2}')" = "$expected_key"
}

# Keep user directives after the managed Host block. Validate the entire
# marker pair before publishing the new file, including on topology refresh.
merge_control_ssh() (
  set -eu
  directory=$1
  config="$directory/config"
  test -d "$directory" && test ! -L "$directory" || exit 1
  test ! -L "$config" || exit 1
  test ! -e "$config" || test -f "$config" || exit 1
  temporary=$(mktemp "$directory/.barn-config.XXXXXX")
  trap 'rm -f -- "$temporary"' EXIT
  cat >"$temporary"
  if test -f "$config"; then
    awk '
      $0 == "# BEGIN BARN" { if (seen++) exit 1; inside=1; next }
      $0 == "# END BARN" { if (!inside) exit 1; inside=0; next }
      !inside { print }
      END { if (inside) exit 1 }
    ' "$config" >>"$temporary" || { echo "malformed Barn SSH config block" >&2; exit 1; }
  fi
  chmod 0600 "$temporary"
  if test -n "${2:-}"; then chown "$2" "$temporary"; fi
  mv -f -- "$temporary" "$config"
)
