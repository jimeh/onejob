# shellcheck shell=bash
# Prepares a new machine for the runner.

# An upgrade of Docker would end the job. This turns off the daily ones, also for a
# timer that fires later. One that runs already holds locks of apt. The update can
# be stopped. The upgrade would go on without its unit, so it has to end by itself.
# Neither unit needs to exist.
echo 'APT::Periodic::Enable "0";' >/etc/apt/apt.conf.d/99onejob
systemctl stop apt-daily.service || true
while [[ $(systemctl is-active apt-daily-upgrade.service) == activating ]]; do
  sleep 1
done

if ! command -v docker >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1
  apt-get update
  apt-get install -y --no-install-recommends -o DPkg::Lock::Timeout=300 docker.io
fi

# Always, because GitHub gives no jobs to a runner that is too old.
# shellcheck disable=SC2154 # The image is assigned in front of common.sh.
docker pull -q "$image"

# As root, cp keeps the owners. Not every image has the tool cache.
mkdir -p /home/runner /opt/hostedtoolcache
docker run --rm --pull never --network none --user root \
  -v /home/runner:/onejob/runner -v /opt/hostedtoolcache:/onejob/toolcache \
  "$image" bash -c 'set -e
cp -a /home/runner/. /onejob/runner/
[[ ! -d /opt/hostedtoolcache ]] || cp -a /opt/hostedtoolcache/. /onejob/toolcache/'

# A runner that cannot start would exit without a job, which looks like success.
# The machine must fail here instead.
if ! runner test -x /home/runner/run.sh; then
  echo "the image has no program /home/runner/run.sh"
  exit 1
fi
runner /home/runner/bin/Runner.Listener --version
