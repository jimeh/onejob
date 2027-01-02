# shellcheck shell=bash
# Runs the setup script during the first boot, and records whether it worked.

# boot.sh refused the disk. The pause is as long as after a setup that failed.
if [[ -e setup ]]; then
  sleep 30 || true
  systemctl poweroff --force
  exit
fi

status=0
(
  umask 022
  cd /
  export HOME=/root ONEJOB_NOTE=/var/lib/onejob/note
  exec bash /var/lib/onejob/setup.sh
) </dev/null >setup.log 2>&1 || status=$?

# Only a recorded success keeps the machine on. Recording can fail too, for
# example because the setup script filled the disk. The pause is long enough for
# onejob to see and log the exit status.
trap 'sleep 30; systemctl poweroff --force' EXIT

# The setup script may have removed the firewall. Without it, the machine must
# not become ready. If the script failed, its status is more useful.
nft -f /run/onejob.nft || [[ $status != 0 ]]

lock
# If this fails, the lock stays held, so that no runner can start before the
# machine powers off.
record setup "$status"
exec 9>&-

[[ $status != 0 ]] || trap - EXIT
