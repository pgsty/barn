#!/bin/bash
set -euo pipefail
unit=/etc/systemd/system/barn-time-agent.service
tmp=$(mktemp "${unit}.XXXXXX")
trap 'rm -f -- "${tmp}"' EXIT
cat >"${tmp}" <<'UNIT'
[Unit]
Description=Barn guest clock over VirtIO
ConditionPathExists=/dev/virtio-ports/org.pgsty.barn.time

[Service]
ExecStart=/usr/bin/python3 -u /usr/local/libexec/barn-time-agent --virtio
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
CapabilityBoundingSet=CAP_SYS_TIME
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
UNIT
chmod 0644 "${tmp}"
mv -f -- "${tmp}" "${unit}"
systemctl daemon-reload
systemctl enable barn-time-agent.service
# A live VM from an older Barn only gets the port at its next cold start.
if [[ -c /dev/virtio-ports/org.pgsty.barn.time ]]; then
  systemctl restart barn-time-agent.service
fi
