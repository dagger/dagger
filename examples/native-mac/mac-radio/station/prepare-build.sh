#!/bin/sh
set -eu

# Fetch exactly the module graph that the Darwin CLI needs. Go verifies the
# module downloads against go.sum before they enter the Mac workspace.
cd /inputs/source
export GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 GOTOOLCHAIN=local
export GOMODCACHE=/inputs/modcache
go list -mod=readonly -deps ./cmd/dagger > /dev/null

# Keep the expanded modules and their checksum records. Omit duplicate zips.
# Fixed header times make identical inputs produce an identical archive.
tar -C /inputs --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
  --exclude='modcache/cache/download/*.zip' \
  -czf /build-inputs.tar.gz source modcache
