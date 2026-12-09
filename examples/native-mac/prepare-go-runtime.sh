set -eu

/usr/bin/tar -xzf go.tar.gz
/bin/mkdir -p runtime

CGO_ENABLED=0 GOCACHE="$PWD/cache" GOTOOLCHAIN=local ./go/bin/go list \
  -deps -export -f '{{if .Export}}{{.ImportPath}} {{.Export}}{{end}}' runtime \
  > runtime-archives.txt

while read -r package archive; do
  [ -n "$package" ] || continue
  name=${archive##*/}
  /bin/cp "$archive" "runtime/$name"
  printf 'packagefile %s=runtime/%s\n' "$package" "$name"
done < runtime-archives.txt > runtime/packages.cfg
