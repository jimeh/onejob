# shellcheck shell=bash
# Arguments: port of the SSH server, then the prefixes that may connect to it.
# Runs early at every boot, before sshd and Docker start.
set -euo pipefail
umask 077

# Cloud-init goes on after a failure, and a machine without a firewall must not.
# The trap prints nothing, because a failure of that would end it.
trap 'systemctl poweroff --force' EXIT

# A machine lives for one boot only: a reboot ended its runner or its setup, and
# neither may run again.
mkdir -p /var/lib/onejob
cd /var/lib/onejob
[[ ! -e booted ]] || exit
: >booted
sync booted . ..

port=$1
shift
# systemd warns about configuration that only root can read.
umask 022

# The chain sees packets before Docker redirects them to a container, so it also
# covers published ports. Loading the file again replaces the table.
#
# Every interface that exists now is outside. A later one is inside if it is
# virtual, like a bridge of Docker. A network card has no kind, so it never is.
# Names say nothing, because jobs choose those of their networks.
{
  cat <<END
table inet onejob
delete table inet onejob
table inet onejob {
  set outside { type iface_index; }
  set sources4 { type ipv4_addr; flags interval; auto-merge; }
  set sources6 { type ipv6_addr; flags interval; auto-merge; }
  chain prerouting {
    type filter hook prerouting priority mangle; policy drop;
    iif lo accept
    ct state established,related accept
    iif != @outside meta iifkind != "none" accept
    # Neighbor discovery and DHCP, which conntrack does not cover.
    icmpv6 type { nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert, mld-listener-query } accept
    meta nfproto ipv4 udp sport 67 udp dport 68 accept
    ip6 daddr fe80::/10 udp dport 546 accept
    ip saddr @sources4 tcp dport $port accept
    ip6 saddr @sources6 tcp dport $port accept
  }
}
END
  for index in /sys/class/net/*/ifindex; do
    [[ $index == */lo/ifindex ]] ||
      echo "add element inet onejob outside { $(<"$index") }"
  done
  for source; do
    family=4
    [[ $source != *:* ]] || family=6
    echo "add element inet onejob sources$family { $source }"
  done
} >/run/onejob.nft
nft -f /run/onejob.nft

# This service flushes all tables when it starts and when it stops. Each command
# is one transaction, so there is no moment without the firewall.
mkdir -p /run/systemd/system/nftables.service.d
cat >/run/systemd/system/nftables.service.d/onejob.conf <<'END'
[Service]
ExecStart=
ExecStart=/usr/sbin/nft 'include "/etc/nftables.conf"; include "/run/onejob.nft"'
ExecReload=
ExecReload=/usr/sbin/nft 'include "/etc/nftables.conf"; include "/run/onejob.nft"'
ExecStop=
ExecStop=/usr/sbin/nft 'flush ruleset; include "/run/onejob.nft"'
END
systemctl daemon-reload

# Match all wins over the global settings of every file, and over the Match
# blocks of later ones. sshd does not run yet. An option that an sshd does not
# know, or AuthenticationMethods, could keep it from starting.
mkdir -p /etc/ssh/sshd_config.d
cat >/etc/ssh/sshd_config.d/00-onejob.conf <<'END'
Match all
  PubkeyAuthentication yes
  PermitRootLogin prohibit-password
  PasswordAuthentication no
  KbdInteractiveAuthentication no
END

trap - EXIT
