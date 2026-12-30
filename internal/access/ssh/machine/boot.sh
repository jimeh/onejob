# shellcheck shell=bash
# Runs early at every boot. A machine lives for one boot only: a reboot ended its
# runner or its setup, and neither may run again.
set -euo pipefail
umask 077
mkdir -p /var/lib/onejob
cd /var/lib/onejob
if [[ -e booted ]]; then
  systemctl poweroff --force
  exit
fi
: >booted
sync booted . ..
