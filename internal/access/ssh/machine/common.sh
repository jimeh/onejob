# shellcheck shell=bash
# Goes in front of the other programs, except boot.sh. /var/lib/onejob holds the
# state of the machine. Its format must stay compatible, because a new version of
# onejob finds machines that an older one created:
#
#   lock    is held while any of the others is read or changed
#   booted  is the name of the machine that booted from the disk. Older versions of
#           onejob left it empty
#   setup   is the exit status of the setup script. It is 1 without a run of the
#           script if the disk is from another machine, see boot.sh
#   claims  has the token of each process that claimed the machine, the last one
#           being the current one
#   queue   is the queue that the machine was given to
#   note    is what the setup script left for the jobs provider, if it did. It is
#           written without the lock, but only read after the setup
#
# The exit codes from 10 on are explained in ssh.go.
set -euo pipefail
umask 077
cd /var/lib/onejob

# It must not contain a dollar sign, see start.sh.
lock() {
  exec 9>>/var/lib/onejob/lock
  flock -w 30 9 || exit 10
}

# record NAME CONTENT writes a file that is complete, or not there at all, even
# if the machine loses power.
record() {
  printf '%s' "$2" >"$1.new"
  sync "$1.new"
  mv -f "$1.new" "$1"
  sync .
}
