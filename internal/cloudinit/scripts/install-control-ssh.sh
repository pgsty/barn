#!/bin/bash
set -euo pipefail
# __BARN_CONTROL_SSH_VARS__
if [[ "${1:-}" != --check ]]; then
  cleanup_staging() {
    rm -f -- /var/lib/barn/control-id_ed25519 /var/lib/barn/control-ssh-config
    if [[ -n "${temporary_key:-}" ]]; then rm -f -- "${temporary_key}"; fi
  }
  temporary_key=
  trap cleanup_staging EXIT
fi
entry=$(getent passwd "${user}")
IFS=: read -r _ _ uid gid _ home _ <<<"${entry}"
[[ "${uid}" =~ ^[0-9]+$ && "${gid}" =~ ^[0-9]+$ ]]
[[ "${home}" == /home/* && -d "${home}" && ! -L "${home}" ]]
[[ "$(readlink -f -- "${home}")" == "${home}" ]]
ssh_dir="${home}/.ssh"
if [[ -e "${ssh_dir}" || -L "${ssh_dir}" ]]; then
  [[ -d "${ssh_dir}" && ! -L "${ssh_dir}" ]]
fi
key="${ssh_dir}/id_ed25519_barn"
config="${ssh_dir}/config"
validate_installed() {
  matches_key "${key}" || { echo "missing or mismatched Barn SSH key: ${key}" >&2; exit 1; }
  [[ -f "${config}" && ! -L "${config}" ]]
  [[ "$(stat -c '%u:%g:%a' "${key}")" == "${uid}:${gid}:600" ]]
  [[ "$(stat -c '%u:%g:%a' "${config}")" == "${uid}:${gid}:600" ]]
  awk '
    $0 == "# BEGIN BARN" { if (seen++) exit 1; inside=1 }
    $0 == "# END BARN" { if (!inside) exit 1; inside=0 }
    inside && $1 == "IdentityFile" && $2 == "~/.ssh/id_ed25519_barn" { found=1 }
    END { if (inside || !found) exit 1 }
  ' "${config}"
}
if [[ "${1:-}" == --check || ( ! -e /var/lib/barn/control-id_ed25519 && ! -e /var/lib/barn/control-ssh-config ) ]]; then
  validate_installed
  exit 0
fi
for staged in /var/lib/barn/control-id_ed25519 /var/lib/barn/control-ssh-config; do
  [[ -f "${staged}" && ! -L "${staged}" && "$(stat -c '%u:%g:%a' "${staged}")" == "0:0:600" ]]
done
matches_key /var/lib/barn/control-id_ed25519
install -d -o "${uid}" -g "${gid}" -m 0700 "${ssh_dir}"
if [[ -e "${key}" || -L "${key}" ]]; then
  matches_key "${key}" || { echo "refusing to replace unrelated SSH key: ${key}" >&2; exit 1; }
else
  temporary_key=$(mktemp "${ssh_dir}/.barn-key.XXXXXX")
  install -o "${uid}" -g "${gid}" -m 0600 /var/lib/barn/control-id_ed25519 "${temporary_key}"
  ln -T -- "${temporary_key}" "${key}"
fi
merge_control_ssh "${ssh_dir}" "${uid}:${gid}" </var/lib/barn/control-ssh-config
validate_installed
