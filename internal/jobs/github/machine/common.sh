# shellcheck shell=bash
# Goes in front of the other two programs, and has the name of the image in front
# of it.
set -euo pipefail

# runner COMMAND... runs a command in a container like the one of the runner. The
# setup checks the runner with it, so that what works there works for a job.
#
# Docker resolves the paths of a bind mount on the machine, so a job needs the same
# directories there. The configuration of the runner is a credential. Without a
# value here, it is not in the arguments.
runner() {
  # shellcheck disable=SC2154 # The image is assigned in front of this file.
  docker run --rm --init --pull never --network host --log-driver none \
    --group-add "$(stat -c %g /var/run/docker.sock)" \
    -e ACTIONS_RUNNER_INPUT_JITCONFIG \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v /home/runner:/home/runner \
    -v /tmp:/tmp \
    -v /opt/hostedtoolcache:/opt/hostedtoolcache \
    "$image" "$@"
}
