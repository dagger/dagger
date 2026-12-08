#!/bin/sh
set -eu
export DAGGER_MAC_CAS_MIB="${DAGGER_MAC_CAS_MIB:-4096}"
mkdir build cache
for name in runner storage scheduler worker; do
  case "$name" in
    worker)
      # The scheduler usually opens its socket in less than 100 ms.
      if [ ! -S queue ]; then sleep 0.025; fi
      if [ ! -S queue ]; then sleep 0.075; fi
      for _ in $(seq 1 119); do [ ! -S queue ] || break; sleep 0.1; done
      ;;
  esac
  echo "(import 'cluster.libsonnet').$name" > "$name.jsonnet"
  # A noninteractive macOS SSH session can have no console for nohup.
  # Ignore SIGHUP and retain the worker PID when exec replaces the shell.
  (
    trap '' HUP
    exec "$HOME/Library/Caches/dagger/mac-worker-v1/bb_$name" "$PWD/$name.jsonnet"
  ) </dev/null > "$name.log" 2>&1 &
  echo "$!" >> pids
done
worker_ready() {
  while IFS= read -r pid; do
    kill -0 "$pid" 2>/dev/null || { cat ./*.log >&2; exit 1; }
  done < pids
  [ -S api ] && [ -S runner ] && [ -S queue ]
}
# Check early for fast starts, then use the normal polling rate. The first
# three delays replace one 250 ms sleep, keeping the 30 second budget.
for delay in 0.025 0.075 0.15; do
  if worker_ready; then exit 0; fi
  sleep "$delay"
done
for _ in $(seq 1 119); do
  if worker_ready; then exit 0; fi
  sleep 0.25
done
cat ./*.log >&2
exit 1
