#!/bin/bash
set -euo pipefail

export PATH="$PWD/.sdk-tools/bin:$PATH"
export HOME="$PWD/home" TMPDIR="$PWD/tmp"
mkdir -p "$HOME" "$TMPDIR"
unset DAGGER_SESSION_PORT DAGGER_SESSION_TOKEN _EXPERIMENTAL_DAGGER_CLI_BIN

if [[ -n ${PROVISION_DOCKER_CONTEXT:-} ]]; then
  printf '%s' "$PROVISION_DOCKER_CONTEXT" | base64 -D | docker context import provision -
  unset PROVISION_DOCKER_CONTEXT
  export DOCKER_CONTEXT=provision
fi

if [[ $_EXPERIMENTAL_DAGGER_RUNNER_HOST == docker-image://* ]]; then
  # The SDK gives the CLI five minutes to start its engine. Pull before that timer.
  image=${_EXPERIMENTAL_DAGGER_RUNNER_HOST#docker-image://}
  trap 'for id in $(docker ps -aq --filter name=dagger-engine); do docker logs "$id" >&2 || true; done' EXIT
  docker pull "$image"
fi

cd src
case "$1" in
  go) go test -v -p 1 -count=1 -run TestProvision ./... ;;
  python) uv run pytest -xm provision ;;
  typescript)
    yarn install --frozen-lockfile
    yarn test:node -g 'Automatic Provisioned CLI Binary'
    yarn test:bun -g 'Automatic Provisioned CLI Binary'
    ;;
esac >&2
printf '%s SDK provisioning passed on %s\n' "$1" "$(uname -m)"
