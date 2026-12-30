# shellcheck shell=bash
# Runs the setup script during the first boot, and records whether it worked.
status=0
(
  umask 022
  cd /
  export HOME=/root
  exec bash /var/lib/onejob/setup.sh
) </dev/null >setup.log 2>&1 || status=$?

lock
record setup "$status"
exec 9>&-

if [[ $status != 0 ]]; then
  # Long enough for onejob to see and log the exit status.
  sleep 30
  systemctl poweroff --force
fi
