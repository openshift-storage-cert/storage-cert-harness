#!/usr/bin/env bash
set -Eeuo pipefail

key=/tmp/ssh-hostkeys/ssh_host_ed25519_key
if [[ ! -f "$key" ]]; then
  ssh-keygen -q -t ed25519 -N '' -f "$key"
fi

exec /usr/sbin/sshd -D -e -f /etc/ssh/sshd_config
