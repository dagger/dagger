#!/bin/sh
# Run on the Mac as the build user. Verified binaries can be baked into a VM.
# Optional arguments set the destination, an offline source, and a staging directory.
set -eu
export LC_ALL=C
umask 077
dest="${1:-$HOME/Library/Caches/dagger/mac-worker-v1}"
source_dir="${2:-}"
stage_dir="${3:-}"
mkdir -p "$dest"
case "$(uname -m)" in arm64) arch=arm64;; x86_64) arch=amd64;; *) exit 1;; esac

install_binary() {
  name=$1 repo=$2 release=$3 arm=$4 intel=$5
  case "$arch" in arm64) digest=$arm;; *) digest=$intel;; esac
  target="$dest/$name"
  if [ ! -x "$target" ] || [ "$(shasum -a 256 "$target" | cut -d' ' -f1)" != "$digest" ]; then
    tmp=$(mktemp "$dest/$name.XXXXXX")
    trap 'rm -f "$tmp"' EXIT
    if [ -n "$source_dir" ]; then
      cp "$source_dir/$name" "$tmp"
    else
      curl --fail --silent --show-error --location --retry 3 "https://github.com/buildbarn/$repo/releases/download/$release/$name.darwin_$arch" -o "$tmp"
    fi
    if [ "$(shasum -a 256 "$tmp" | cut -d' ' -f1)" != "$digest" ]; then
      printf 'SHA-256 verification failed for %s\n' "$name" >&2
      exit 1
    fi
    chmod 700 "$tmp"
    mv "$tmp" "$target"
    trap - EXIT
  fi
  if [ -n "$stage_dir" ]; then
    cp -c "$target" "$stage_dir/$name"
    chmod 644 "$stage_dir/$name"
  fi
}

re=20261202T030239Z-48fc8b7
install_binary bb_runner bb-remote-execution "$re" 3c90e1eb0147e44cbb6efa08b1cc6159f6350437018672bcc064d4ce246ea12c 63b501938717ce41e7a7a9294c2096cca26bb807799367397174791531978777
install_binary bb_scheduler bb-remote-execution "$re" 02d33f1fa11b6c7c4b34ca8ca657641920841412b979e5f04cb090aefd24c90f 16dd3711f7a0dcc45cd08766cff1eb718d9e7362d25a9ea4f33f4209f3d03688
install_binary bb_worker bb-remote-execution "$re" 9cb4bcb206f5c4015d22cca049f3054c8e0f50e4b44b52b2b08bd32fab669ab6 8a1f5d4451cc8e559ad9b6f41d49a03c37e0cf61b807682e66833d779f8e7f8d
install_binary bb_storage bb-storage 20261204T095054Z-f65db1a 822425804b05bfffe27340203d3e339133a481332cef99edffcda4625e61cc63 1d11c38ff04dbb582405fb75fd0f088c8384a6486d39d98e0bc53d9e4e45d503
