# A machine as onejob expects it, for the integration tests. Cloud-init sets it
# up like a real one. It must not contain host keys of its own.
FROM ubuntu:24.04
RUN apt-get update \
  && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    cloud-init dbus openssh-server systemd systemd-sysv \
  && rm -rf /etc/ssh/ssh_host_* /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
# systemd needs a writable cgroup tree, which an unprivileged container only gets
# this way.
CMD ["sh", "-c", "mount -o remount,rw /sys/fs/cgroup && exec /sbin/init"]
