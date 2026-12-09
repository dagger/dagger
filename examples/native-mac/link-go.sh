set -eu

prefix=/opt/dagger-go
go="$prefix/go/bin/go"

printf '%s\n' 'packagefile example.com/native-mac-demo/first=first.a' \
  'packagefile example.com/native-mac-demo/second=second.a' > packages.cfg
"$go" tool compile -p main -pack -importcfg packages.cfg -o main.a main.go
/bin/cat "$prefix/runtime.cfg" >> packages.cfg
"$go" tool link -importcfg packages.cfg -o app main.a
