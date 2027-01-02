# shellcheck shell=bash
# Argument: host name of this machine. Prepares a new machine for a disk template and
# powers it off. An operator runs it as root. The setup script is in front of it, in the
# variable setup.
set -euo pipefail

refuse() {
  echo "onejob: $1. Nothing was changed." >&2
  exit 1
}

# All work is in here, so a file whose end is missing does nothing.
prepare() {
  # The name keeps this from running on the wrong computer. The error does not show
  # the right one, because someone could copy it without a look at the machine.
  [[ $# == 1 ]] || refuse "the only argument must be the host name of the machine to prepare"
  [[ $1 == "$(uname -n)" ]] || refuse "the host name of this machine is not the one in the argument"

  [[ $EUID == 0 ]] || refuse "only root can do this"
  # shellcheck source=/dev/null
  [[ $(. /etc/os-release && echo "$ID $VERSION_ID") == "ubuntu 24.04" ]] ||
    refuse "this is not Ubuntu 24.04"
  systemd-detect-virt --quiet --vm || refuse "this is not a virtual machine"
  command -v cloud-init >/dev/null || refuse "cloud-init is not installed"
  [[ ! -e /var/lib/onejob && ! -e /etc/ssh/sshd_config.d/00-onejob.conf ]] ||
    refuse "onejob used this machine, and a job may have run on it. Use a new machine"
  # 1 means that there is none, and anything else above 0 that the search failed.
  local status=0
  pgrep -x onejob >/dev/null || status=$?
  [[ $status != 0 ]] || refuse "onejob runs on this computer. Use a new machine"
  [[ $status == 1 ]] || refuse "cannot find out whether onejob runs on this computer"
  # No machine from the template would load its firewall or run its setup.
  [[ $(cloud-init status) != *disabled* ]] || refuse "cloud-init is disabled"

  echo "onejob: waiting for cloud-init"
  status=0
  cloud-init status --wait || status=$?
  # 2 is a warning.
  [[ $status == [02] ]] || refuse "cloud-init failed on this machine"

  echo "onejob: running the setup"
  status=0
  (
    umask 022
    cd /
    export HOME=/root
    unset ONEJOB_NOTE
    # shellcheck disable=SC2154 # It is assigned in front of this file.
    exec bash -c "$setup"
  ) </dev/null || status=$?
  if [[ $status != 0 ]]; then
    echo "onejob: the setup failed with exit status $status. The machine is not ready for a" \
      "template, but you can still log in. Solve the problem and run this again." >&2
    exit 1
  fi

  # From here on, a lost connection must not stop this.
  trap '' HUP PIPE
  cat <<'END' || true

onejob: The setup is done. This machine now loses all keys and passwords, so nobody can
log in anymore, and then it powers off. Do not start it again before you have made the
template. If it does not power off, delete it and begin with a new machine.
END
  exec 3>&2 >/run/onejob-template.log 2>&1
  trap failed EXIT

  local home
  while IFS=: read -r _ _ _ _ _ home _; do
    rm -rf "$home/.ssh" "$home/.docker"
  done </etc/passwd
  rm -f /etc/ssh/ssh_host_*
  # Every password that is empty or not just a mark like * or !. A locked one still has
  # its hash behind the mark.
  sed -i -E 's/^([^:]*):(|[^:]*[^:!*][^:]*):/\1:*:/' /etc/shadow
  rm -f /etc/shadow-

  # cloud-init takes a machine from the template for a new one then. The seed can have
  # the user data of this one. Not every version can remove the two files.
  cloud-init clean --logs --seed
  rm -f /etc/netplan/50-cloud-init.yaml /etc/ssh/sshd_config.d/50-cloud-init.conf
  # Without the first command, journald would make a new file at once.
  journalctl --relinquish-var
  # It has copies of the logs, and not every machine has it.
  if systemctl is-active --quiet rsyslog.service; then
    systemctl stop syslog.socket rsyslog.service
  fi
  rm -rf /var/log/journal/*
  find /var/log -type f -delete
  # Stopping this writes the file.
  systemctl stop systemd-random-seed.service
  rm -f /var/lib/systemd/random-seed
  # With an empty file, systemd makes a new ID, but it prefers the one of D-Bus. The
  # option of cloud-init for this would also make systemd enable services that are off.
  rm -f /var/lib/dbus/machine-id
  : >/etc/machine-id

  sync
  trap - EXIT
  systemctl poweroff || failed
}

failed() {
  {
    cat /run/onejob-template.log
    echo "onejob: this failed. Do not make a template from this machine. Delete it, and begin" \
      "with a new one."
  } >&3 2>&1 || true
  exit 1
}

prepare "$@"
