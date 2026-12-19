#!/bin/sh
set -eu

printf '%s\n' 'packagefile example.com/native-mac-demo/first=first.a' \
  'packagefile example.com/native-mac-demo/second=second.a' > packages.cfg
./compile -trimpath "$PWD=>example.com/native-mac-demo" -p main -pack -importcfg packages.cfg -o main.a main.go
/bin/cat runtime/packages.cfg >> packages.cfg
./link -importcfg packages.cfg -o app main.a
