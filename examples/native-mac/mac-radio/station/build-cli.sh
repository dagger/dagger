#!/bin/sh
set -eu

revision=${1:-}
case "$revision" in
    ''|*[!0123456789abcdef]*) printf '%s\n' 'Supply a full Git revision.' >&2; exit 2 ;;
esac
case ${#revision} in
    40|64) ;;
    *) printf '%s\n' 'Supply a full Git revision.' >&2; exit 2 ;;
esac

if [ "$(/usr/bin/uname -s)" != Darwin ] || [ "$(/usr/bin/uname -m)" != arm64 ]; then
    printf '%s\n' 'This build requires an ARM64 Mac.' >&2
    exit 2
fi

workspace=$(pwd -P)
build_dir=$(/usr/bin/mktemp -d "${TMPDIR:-/private/tmp}/mac-radio-go.XXXXXXXX")
cleanup() {
    # Go keeps module cache directories read-only.
    /usr/bin/find "$build_dir" -type d ! -perm -0200 -exec /bin/chmod u+w {} +
    /bin/rm -rf "$build_dir"
}
trap cleanup EXIT

# Verify the official Go 1.27.4 Darwin arm64 archive before extracting it.
go_sha256=91a44a2b8a716600ad94a4f143e156116620db8828086a6e3602291be9bd0bb4
printf '%s  %s\n' "$go_sha256" go.tar.gz | /usr/bin/shasum -a 256 -c -
/usr/bin/tar -xzf go.tar.gz -C "$build_dir"
/usr/bin/tar -xzf build-inputs.tar.gz -C "$build_dir"

export GOTOOLCHAIN=local GOENV=off GOWORK=off GOOS=darwin GOARCH=arm64 CGO_ENABLED=0
export GOMODCACHE="$build_dir/modcache" GOCACHE="$build_dir/go-cache"
# The preparation step downloaded and checked the modules. Build offline.
export GOPROXY=off GOSUMDB=off

buildinfo=github.com/dagger/dagger/internal/version/buildinfo
cd "$build_dir/source"
"$build_dir/go/bin/go" build -mod=readonly -buildvcs=false -trimpath \
    -ldflags "-s -w -X $buildinfo.InjectedVCS=git -X $buildinfo.InjectedVCSRevision=$revision -X $buildinfo.InjectedVCSModified=false" \
    -o "$workspace/dagger" ./cmd/dagger
"$workspace/dagger" version
