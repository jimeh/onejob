# shellcheck shell=bash
# Arguments: token, length of the script in bytes, queue. The script is on stdin.
token=$1
length=$2
queue=$3

# This is a tmpfs, so the script never gets to the disk.
mkdir -p /run/onejob
script=$(mktemp /run/onejob/script.XXXXXX)
trap 'rm -f "$script"' EXIT
cat >"$script"
# A connection that is lost looks like the end of the script.
[[ $(stat -c %s "$script") == "$length" ]] || exit 12

lock
[[ ! -e queue ]] || exit 13
[[ -e claims ]] || exit 14
claims=$(<claims)
[[ ${claims##*$'\n'} == "$token" ]] || exit 14
[[ -e setup && $(<setup) == 0 ]] || exit 15

# The program of the unit. It waits until this one recorded the queue or failed.
# Without a record it fails, and the machine powers off.
#
# The lock is closed, or every Check would wait for the runner. The script is not
# passed on stdin, because a command in it could read the rest of it.
#
# systemd replaces variables in the command of a unit, so there must not be a
# dollar sign in here.
runner() {
  set -euo pipefail
  lock
  [[ -s /var/lib/onejob/queue ]]
  sync /var/lib/onejob/queue /var/lib/onejob
  exec 9>&-
  exec bash /run/onejob/runner
}

# From here on systemd powers the machine off, whatever happens to this program.
# RefuseManualStop keeps needrestart from restarting the unit after a package was
# upgraded, which would end the job.
mv -f "$script" /run/onejob/runner
if ! systemd-run --quiet --unit=onejob-runner --description='onejob runner' \
  -p Type=exec -p User=root \
  -p SuccessAction=poweroff-force -p FailureAction=poweroff-force \
  -p StandardOutput=null -p StandardError=null \
  -p OOMPolicy=continue -p TasksMax=infinity -p RefuseManualStop=yes \
  bash -c "$(declare -f lock runner); runner" >/dev/null 2>&1; then
  rm -f /run/onejob/runner
  exit 16
fi
record queue "$queue"
