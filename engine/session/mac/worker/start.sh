#!/bin/sh
set -eu
export DAGGER_MAC_CAS_MIB="${DAGGER_MAC_CAS_MIB:-4096}"
mkdir build cache
for name in runner storage scheduler worker; do
  case "$name" in
    worker)
      for _ in $(seq 1 120); do [ ! -S queue ] || break; sleep 0.1; done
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
for _ in $(seq 1 120); do
  while IFS= read -r pid; do
    kill -0 "$pid" 2>/dev/null || { cat ./*.log >&2; exit 1; }
  done < pids
  if [ -S api ] && [ -S runner ] && [ -S queue ]; then exit 0; fi
  sleep 0.25
done
cat ./*.log >&2
exit 1
