#!/bin/bash
set -euo pipefail

tools="$PWD/.sdk-tools"
export PATH="$tools/bin:$tools/go/bin:$tools/node/bin:$tools/yarn/bin:$PATH"
export HOME="$PWD/home" TMPDIR="$PWD/tmp"
mkdir -p "$HOME" "$TMPDIR"
unset DAGGER_SESSION_PORT DAGGER_SESSION_TOKEN _EXPERIMENTAL_DAGGER_CLI_BIN

dump_engine_logs() {
  while IFS= read -r id; do
    docker logs "$id" >&2 || true
  done < <(docker ps -aq --filter name=dagger-engine)
}

if [[ $_EXPERIMENTAL_DAGGER_RUNNER_HOST == docker-image://* ]]; then
  export DOCKER_CONFIG="$HOME/.docker"
  printf '%s' "${PROVISION_DOCKER_CONTEXT:?Set a Docker context for the test daemon.}" |
    base64 -D | docker context import provision - >&2
  unset PROVISION_DOCKER_CONTEXT
  export DOCKER_CONTEXT=provision

  # The SDK gives the CLI five minutes to start its engine. Pull before that timer.
  image=${_EXPERIMENTAL_DAGGER_RUNNER_HOST#docker-image://}
  image=${image%%\?*}
  trap dump_engine_logs EXIT
  docker pull "$image" >&2
fi

cd src
case "${1:-}" in
  go)
    GOTOOLCHAIN=auto go test -v -p 1 -count=1 -run TestProvision ./...
    ;;
  python)
    uv run pytest -xm provision
    ;;
  node|bun)
    yarn install --frozen-lockfile
    yarn "test:$1" -g 'Automatic Provisioned CLI Binary'
    ;;
  *)
    printf 'Unknown SDK provisioning suite: %s\n' "${1:-}" >&2
    exit 2
    ;;
esac >&2
printf '%s SDK provisioning passed on %s\n' "$1" "$(uname -m)"
