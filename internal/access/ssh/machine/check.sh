# shellcheck shell=bash
# Arguments: token. Prints what is known about the machine as one word on a line,
# and the queue or the exit status after it. A NUL byte, which no queue contains,
# proves that nothing of the queue is missing.
token=$1

lock
if [[ -e queue ]]; then
  [[ -s queue ]] || exit 11
  echo queue
  cat queue
  printf '\0'
  exit
fi
if [[ ! -e setup ]]; then
  echo booting
  exit
fi
status=$(<setup)
if [[ $status != 0 ]]; then
  printf 'failed\n%s' "$status"
  exit
fi

claims=
[[ ! -e claims ]] || claims=$(<claims)
if [[ ${claims##*$'\n'} != "$token" ]]; then
  # A Check that was delayed must not take the machine back from the process
  # that claimed it after this one.
  [[ $'\n'$claims$'\n' != *$'\n'"$token"$'\n'* ]] || exit 14
  record claims "${claims:+$claims$'\n'}$token"
fi
echo idle
