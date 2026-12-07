#!/bin/sh
set -eu

# Keep the toolchain and Go caches out of the returned workspace.
tools=$(mktemp -d "${TMPDIR%/}/dagger-cli-tools.XXXXXXXX")
tar -xzf go.tar.gz -C "$tools"
export CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off
export GOCACHE="$tools/cache" GOMODCACHE="$tools/modules"

buildinfo=github.com/dagger/dagger/internal/version/buildinfo
"$tools/go/bin/go" -C src build -trimpath -buildvcs=false \
  -ldflags "-s -w -X $buildinfo.InjectedVCS=git -X $buildinfo.InjectedVCSRevision=$1 -X $buildinfo.InjectedVCSModified=false" \
  -o ../dagger ./cmd/dagger
./dagger version
rm -rf src go.tar.gz build.sh
