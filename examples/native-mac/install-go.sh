set -eu

prefix=/opt/dagger-go
/bin/mkdir -p "$prefix/cache"
/usr/bin/tar -xzf go.tar.gz -C "$prefix"

# Save the runtime archives that the linker needs in the VM snapshot.
CGO_ENABLED=0 GOCACHE="$prefix/cache" GOTOOLCHAIN=local "$prefix/go/bin/go" list \
  -deps -export -f '{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}' runtime \
  > "$prefix/runtime.cfg"
/bin/chmod -R a+rX "$prefix"
/bin/rm go.tar.gz install-go.sh
