#!/bin/sh
set -eu
worker_dir=$1
root=$DAGGER_MAC_SHARED_WORKER

umask 077
mkdir -m 0711 "$root"
mkdir -m 0711 "$root/clients"
mkdir "$root/admin"
# The provider SSH forward must reach the REAPI socket. Lease users
# cannot traverse this directory or reach any of the service sockets.
/bin/chmod +a "user:dagger allow search" "$root/admin"
for slot in $(seq 0 "$((DAGGER_MAC_SHARED_SLOTS - 1))"); do
    mkdir -m 0711 "$root/$slot"
    mkdir "$root/$slot/build" "$root/$slot/cache" "$root/$slot/ctl"
done
cd "$root/admin"
cp "$worker_dir/cluster.libsonnet" "$worker_dir/shared-cluster.libsonnet" .

start() {
    name=$1
    shift
    (
        trap '' HUP
        # The parent directories control access. The worker must create
        # executable inputs and directories the lease user can read.
        umask 000
        exec "$@"
    ) </dev/null > "$name.log" 2>&1 &
    echo "$!" > "$name.pid"
}

fail() {
    cat ./*.log >&2
    exit 1
}
check_pids() {
    for pid in ./*.pid; do
        kill -0 "$(cat "$pid")" || fail
    done
}
wait_socket() {
    for _ in $(seq 1 400); do
        check_pids
        if [ -S "$1" ]; then return; fi
        sleep .025
    done
    fail
}

for name in storage scheduler; do
    printf '(import "shared-cluster.libsonnet").%s\n' "$name" > "$name.jsonnet"
    start "$name" "$worker_dir/bb_$name" "$PWD/$name.jsonnet"
done
wait_socket api
wait_socket queue
wait_socket control
start gate "$worker_dir/dagger" internal-mac-worker-gate "$root" "$MAC_STATE"
wait_socket gate
wait_socket execute
/bin/chmod 0600 execute queue control gate
# Only the provider account may open the gate through SSH.
/usr/sbin/chown dagger gate
printf '(import "shared-cluster.libsonnet").worker\n' > worker.jsonnet
start worker "$worker_dir/bb_worker" "$PWD/worker.jsonnet"
"$worker_dir/dagger" internal-mac-worker-ready "$root" || fail
check_pids
