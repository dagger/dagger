package main

// engineDumpWatchdog is a shell script that runs the test runner and writes
// the test engine's goroutines to stderr at the given times. Its arguments
// are a number of seconds and a label for each dump, then "--", then the
// runner's command.
//
// Use direct HTTP from the runner: asking the engine to execute a dump command
// would itself need the cache locks we may be trying to diagnose. Each timer is
// relative to runner startup, independent of earlier requests, and both the
// timer and an in-flight request are reaped when the tests finish.
//
//nolint:gosec // G101: this constant is a shell script, not a credential.
const engineDumpWatchdog = `
engine_url='http://daggerengine:6060/debug/pprof/goroutine?debug=2'
runner=
watchers=
spawning=false
exit_status=
request_exit() {
  if "$spawning"; then
    exit_status=$1
  else
    exit "$1"
  fi
}
finish_spawn() {
  spawning=false
  if [ -n "$exit_status" ]; then exit "$exit_status"; fi
}
cleanup() {
  trap - EXIT
  if [ -n "$runner" ]; then
    kill -TERM "$runner" 2>/dev/null || :
  fi
  for pid in $watchers; do
    kill -TERM "$pid" 2>/dev/null || :
  done
  wait
}
trap cleanup EXIT
trap 'request_exit 129' HUP
trap 'request_exit 130' INT
trap 'request_exit 143' TERM

watch_dump() {
  child=
  spawning=false
  exit_status=
  trap 'if [ -n "$child" ]; then kill -TERM "$child" 2>/dev/null || :; wait "$child" 2>/dev/null || :; fi' EXIT
  trap 'request_exit 0' HUP INT TERM
  start_child() {
    # A signal may arrive between spawning the child and recording its PID.
    # Defer exit until the EXIT trap can kill and reap that child.
    spawning=true
    "$@" &
    child=$!
    finish_spawn
  }
  start_child sleep "$1"
  wait "$child" || return
  child=
  printf '\n=== BEGIN engine goroutine dump after %s: %s ===\n' "$2" "$engine_url" >&2
  start_child curl --fail --silent --show-error --connect-timeout 5 --max-time 30 "$engine_url" >&2
  if wait "$child"; then
    result=0
  else
    result=$?
  fi
  child=
  printf '\n=== END engine goroutine dump after %s: %s (curl exit %s) ===\n' "$2" "$engine_url" "$result" >&2
}

while [ "$1" != "--" ]; do
  spawning=true
  watch_dump "$1" "$2" &
  watchers="$watchers $!"
  finish_spawn
  shift 2
done
shift
spawning=true
"$@" &
runner=$!
finish_spawn
wait "$runner"
result=$?
runner=
exit "$result"
`
