# A machine as onejob expects it, for the integration tests. Cloud-init sets it
# up like a real one. It must not contain host keys of its own.
FROM ubuntu:24.04 AS machine
RUN apt-get update \
  && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    cloud-init dbus iproute2 nftables openssh-server systemd systemd-sysv \
  && rm -rf /etc/ssh/ssh_host_* /var/lib/apt/lists/*
# Docker configured the network, and the machine has the capability to change it.
RUN systemctl mask systemd-networkd.service systemd-networkd.socket \
    systemd-networkd-wait-online.service \
  && echo 'network: {config: disabled}' >/etc/cloud/cloud.cfg.d/99-network.cfg
STOPSIGNAL SIGRTMIN+3
# systemd needs a writable cgroup tree, which an unprivileged container only gets
# this way. The first argument of the container is a script that runs before it.
ENTRYPOINT ["bash", "-ec", "mount -o remount,rw /sys/fs/cgroup; eval \"$1\"; exec /sbin/init", "bash"]

# The same machine with Docker, like one from a disk template that was made by hand.
FROM machine AS docker
RUN apt-get update \
  && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends docker.io \
  && rm -rf /var/lib/apt/lists/*
