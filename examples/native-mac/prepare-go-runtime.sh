#!/bin/sh
set -eu

work=$(mktemp -d "$TMPDIR/go-runtime.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
/usr/bin/tar -xzf go.tar.gz -C "$work"
/bin/mkdir -p runtime

CGO_ENABLED=0 GOCACHE="$work/cache" GOTOOLCHAIN=local "$work/go/bin/go" list -trimpath \
  -deps -export -f '{{if .Export}}{{.ImportPath}} {{.Export}}{{end}}' runtime \
  > "$work/archives"

while read -r package archive; do
  [ -n "$package" ] || continue
  name=${archive##*/}
  /bin/cp "$archive" "runtime/$name"
  printf 'packagefile %s=runtime/%s\n' "$package" "$name"
done < "$work/archives" > runtime/packages.cfg
