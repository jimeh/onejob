# shellcheck shell=bash
# Arguments: token, how many bytes of the note to print at most. Prints what is known
# about the machine as one word on a line, and the queue or the exit status after it.
# A NUL byte, which no queue contains, proves that nothing of the queue is missing.
# The end of the output of the setup follows the exit status, on the next line. For an
# idle machine with a note, the note and a NUL byte are in front of the word idle.
token=$1
length=$2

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
  printf 'failed\n%s\n' "$status"
  tail -c 4096 setup.log 2>/dev/null || true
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
if [[ -f note && -s note ]]; then
  echo note
  # The machine is good without the note too. A second NUL byte makes onejob ignore a part
  # of it.
  head -c "$length" note 2>/dev/null || printf '\0'
  printf '\0'
fi
echo idle
