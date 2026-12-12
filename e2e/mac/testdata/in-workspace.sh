#!/bin/sh
set -eu
test "$(/usr/bin/uname -sm)" = "Darwin arm64"
if [ "${1:-}" = "--clear-staging" ]; then
  shift
  workspace=$PWD
  # Keep files outside the staging directories for the workspace capture.
  trap '
    status=$?
    /bin/rm -rf "$workspace/src" "$workspace/.client-tools" "$workspace/.python" "$workspace/.home" || exit 1
    exit "$status"
  ' EXIT
fi
tools="$PWD/.client-tools"
export PATH="$tools/bin:$tools/go/bin:$tools/node/bin:$tools/yarn/bin:/usr/bin:/bin:/usr/sbin:/sbin"
# uv's Python must keep the same path when a cached virtualenv is restored.
export UV_PYTHON_INSTALL_DIR="$PWD/.python" UV_LINK_MODE=copy
export HOME="${HOME:-$PWD/.home}" TMPDIR="${HOME:-$PWD/.home}/tmp"
export DOCKER_CONFIG="$HOME/.docker"
unset DAGGER_ENGINE DAGGER_CLOUD_ENGINE DAGGER_SESSION_PORT DAGGER_SESSION_TOKEN _EXPERIMENTAL_DAGGER_CLI_BIN
mkdir -p "$TMPDIR"
cd src
"$@"
