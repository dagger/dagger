#!/bin/bash
set -euo pipefail

cli_url=$1
checksums_url=$2
runner_host=$3
tool_path=$4
docker_host=$5

workspace=$PWD
src_root=${6:-$workspace/src}
scratch=$(mktemp -d "$workspace/provision.XXXXXXXX")
engine_image=

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$engine_image" ]]; then
    local ids id
    ids=$(docker ps -aq --filter name=dagger-engine || true)
    if [[ -n "$ids" ]]; then
      docker ps -a --filter name=dagger-engine || true
      for id in $ids; do
        printf '\nEngine container %s\n' "$id"
        docker logs "$id" || true
      done
    else
      printf 'No dagger-engine containers found.\n'
    fi
  fi
  rm -rf "$scratch" || true
  exit "$status"
}
trap 'cleanup >&2' EXIT

export PATH="${tool_path:+$tool_path:}/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
mkdir -p "$scratch/home" "$scratch/tmp"

require_tool() {
  if ! command -v "$1" >/dev/null; then
    printf 'Cannot find %s on the Mac.\n' "$1" >&2
    exit 1
  fi
}

for tool in go uv node yarn bun; do
  require_tool "$tool"
done

if [[ "$runner_host" == docker-image://* ]]; then
  require_tool docker
  # Get the socket from the Mac before replacing its Docker configuration.
  if [[ -z "$docker_host" ]]; then
    docker_host=${DOCKER_HOST:-$(docker context inspect --format '{{ .Endpoints.docker.Host }}')}
  fi
  export DOCKER_HOST="$docker_host"
  engine_image=${runner_host#docker-image://}
fi

unset DAGGER_SESSION_PORT DAGGER_SESSION_TOKEN _EXPERIMENTAL_DAGGER_CLI_BIN
unset DOCKER_CONFIG DOCKER_CONTEXT
export HOME="$scratch/home" TMPDIR="$scratch/tmp" XDG_CACHE_HOME="$scratch/home/.cache"
export UV_PYTHON_INSTALL_DIR="$scratch/home/.local/share/uv/python"
export _INTERNAL_DAGGER_TEST_CLI_URL="$cli_url"
export _INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL="$checksums_url"
export _EXPERIMENTAL_DAGGER_RUNNER_HOST="$runner_host"

{
  if [[ -n "$engine_image" ]]; then
    # Keep the cold image pull outside the SDK provisioning timeout.
    time docker pull "$engine_image"
    docker image inspect "$engine_image" --format '{{ .ID }}'
  fi

  printf '\nTest Go SDK\n'
  cd "$src_root/sdk/go"
  go test -v -p 1 -count=1 -run TestProvision ./...

  printf '\nTest Python SDK\n'
  cd "$src_root/sdk/python"
  uv run pytest -xm provision

  printf '\nTest TypeScript SDK (Node)\n'
  cd "$src_root/sdk/typescript"
  yarn install
  yarn test:node -g 'Automatic Provisioned CLI Binary'

  printf '\nTest TypeScript SDK (Bun)\n'
  yarn test:bun -g 'Automatic Provisioned CLI Binary'
} >&2

printf 'Mac SDK provisioning passed for Go, Python, Node, and Bun.\n'
