#!/usr/bin/env bash
# Sourced at the command boundary of hc-space-run (or run as ID -- COMMAND ...).
# Keep the original wrapper PID, foreground process group and terminal fds.
set -euo pipefail

track_run() {
  [[ $# -ge 3 && $1 =~ ^[0-9a-f]{32}$ && $2 == -- ]] || return 2
  local id=$1 child sig=0 interrupted adapter
  shift 2
  # Keep the admitted adapter across a generation swap until finish, without
  # leaking that handle into the command or the review shell.
  exec {adapter}<"${BASH_SOURCE[0]%/*}/track-hook.py" || exit 125
  # The subshell becomes the command, so its recorded PID/ticks survive exec.
  # Explicit stdin and signal dispositions undo Bash's async-job defaults.
  (
    python3 -IB "/proc/self/fd/$adapter" start "$id" "$$" "$BASHPID" </dev/null || exit 125
    exec {adapter}<&-
    # env would reinterpret a command name containing '=' as an assignment.
    if [[ $1 == *=* ]]; then exec -- "$@"; fi
    exec /usr/bin/env --default-signal=INT,QUIT -- "$@"
  ) <&0 &
  child=$!
  trap 'interrupted=1; sig=1;  kill -HUP  "$child" 2>/dev/null || :' HUP
  trap 'interrupted=1; sig=2;  kill -INT  "$child" 2>/dev/null || :' INT
  trap 'interrupted=1; sig=3;  kill -QUIT "$child" 2>/dev/null || :' QUIT
  trap 'interrupted=1; sig=15; kill -TERM "$child" 2>/dev/null || :' TERM
  # A trapped signal interrupts wait; the child may handle it and return a
  # different status. Reap it before journaling, never fabricate 128 + sig.
  while :; do
    interrupted=0
    RC=0
    wait "$child" 2>/dev/null || RC=$?
    (( interrupted )) || break
  done
  trap - HUP INT QUIT TERM
  # A reporter error cannot replace the observed command result. The adapter
  # journals the terminal payload before trying dfc, never after review linger.
  python3 -IB "/proc/self/fd/$adapter" finish "$id" "$$" "$child" "$RC" "$sig" </dev/null || :
  exec {adapter}<&-
  if (( sig )); then exit "$RC"; fi
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  track_run "$@"
  exit "$RC"
fi
