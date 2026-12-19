#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
export GOARCH=amd64 CGO_ENABLED=0
GOOS=windows go build -o "$build/step.exe" ./guest
GOOS=windows go build -ldflags="-s -w" -o "$build/dagger.exe" ../dagger
GOOS=linux go build -o "$build/provider" .
cp Dockerfile run.ps1 status.ps1 "$build/"
docker build --platform linux/amd64 -t "${1:-dagger-windows-provider}" "$build/"
