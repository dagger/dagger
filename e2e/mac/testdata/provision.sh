#!/bin/bash
set -euo pipefail

test "$(uname -s):$(uname -m)" = Darwin:arm64

tools="$PWD/.client-tools"
export PATH="$tools/bin:$tools/go/bin:$tools/node/bin:$tools/yarn/bin:$PATH"
export HOME="$PWD/home" TMPDIR="$PWD/tmp"
mkdir -p "$HOME" "$TMPDIR"
unset DAGGER_ENGINE DAGGER_SESSION_PORT DAGGER_SESSION_TOKEN _EXPERIMENTAL_DAGGER_CLI_BIN
unset DOCKER_CONTEXT DOCKER_TLS DOCKER_TLS_VERIFY
export DOCKER_CONFIG="$HOME/.docker"

# The client gives the CLI five minutes to start its engine. Pull before that timer.
docker pull "${_EXPERIMENTAL_DAGGER_RUNNER_HOST#docker-image://}" >&2

cd src
case "${1:-}" in
  go)
    go test -v -p 1 -count=1 -run '^TestProvision$' . | tee "$TMPDIR/go-provision.log"
    grep -q '^--- PASS: TestProvision (' "$TMPDIR/go-provision.log" || {
      echo "The Go provisioning test did not pass or did not run." >&2
      exit 1
    }
    ;;
  python)
    uv run pytest -xm provision
    ;;
  node|bun)
    yarn install --frozen-lockfile
    yarn "test:$1" --fail-zero --forbid-pending -g 'Automatic Provisioned CLI Binary'
    ;;
  *)
    printf 'Unknown client provisioning suite: %s\n' "${1:-}" >&2
    exit 2
    ;;
esac >&2
printf '%s client provisioning passed on %s\n' "$1" "$(uname -m)"
