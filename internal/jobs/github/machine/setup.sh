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

# onejob warns if the image is old. The machine is good without this too.
docker image inspect --format '{{.Created}}' "$image" >"${ONEJOB_NOTE:-/dev/null}" || true

# A disk template can have files of an older runner. They must not mix with those of
# this image.
rm -rf /home/runner /opt/hostedtoolcache

# As root, cp keeps the owners. Not every image has the tool cache.
mkdir -p /home/runner /opt/hostedtoolcache
docker run --rm --pull never --network none --user root \
  -v /home/runner:/onejob/runner -v /opt/hostedtoolcache:/onejob/toolcache \
  "$image" bash -c 'set -e
cp -a /home/runner/. /onejob/runner/
[[ ! -d /opt/hostedtoolcache ]] || cp -a /opt/hostedtoolcache/. /onejob/toolcache/'

# A runner that cannot start would exit without a job, which looks like success.
# The machine must fail here instead. run.sh hides most failures in its exit
# status, so only the line with the version proves that the runner started.
output=$(runner /home/runner/run.sh --version </dev/null) || true
echo "$output"
if ! grep -qxE '[0-9]+(\.[0-9]+)+' <<<"$output"; then
  echo "the runner in the image does not start"
  exit 1
fi
