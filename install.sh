#!/bin/sh

set -e

name="dagger"
base="https://dl.dagger.io"

cat /dev/null <<EOF
------------------------------------------------------------------------
https://github.com/client9/shlib - portable posix shell functions
Public domain - http://unlicense.org
https://github.com/client9/shlib/blob/master/LICENSE.md
but credit (and pull requests) appreciated.
------------------------------------------------------------------------
EOF
is_command() {
  command -v "$1" >/dev/null
}
echoerr() {
  echo "$@" 1>&2
}
log_prefix() {
  echo "$0"
}
_logp=7
log_set_priority() {
  _logp="$1"
}
log_priority() {
  if test -z "$1"; then
    echo "$_logp"
    return
  fi
  [ "$1" -le "$_logp" ]
}
log_tag() {
  case $1 in
    0) echo "emerg" ;;
    1) echo "alert" ;;
    2) echo "crit" ;;
    3) echo "err" ;;
    4) echo "warning" ;;
    5) echo "notice" ;;
    6) echo "info" ;;
    7) echo "debug" ;;
    *) echo "$1" ;;
  esac
}
log_debug() {
  log_priority 7 || return 0
  echoerr "$(log_prefix)" "$(log_tag 7)" "$@"
}
log_info() {
  log_priority 6 || return 0
  echoerr "$(log_prefix)" "$(log_tag 6)" "$@"
}
log_err() {
  log_priority 3 || return 0
  echoerr "$(log_prefix)" "$(log_tag 3)" "$@"
}
log_crit() {
  log_priority 2 || return 0
  echoerr "$(log_prefix)" "$(log_tag 2)" "$@"
}
uname_os() {
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$os" in
    cygwin_nt*) os="windows" ;;
    mingw*) os="windows" ;;
    msys_nt*) os="windows" ;;
  esac
  echo "$os"
}
uname_arch() {
  arch=$(uname -m)
  case $arch in
    x86_64) arch="amd64" ;;
    x86) arch="386" ;;
    i686) arch="386" ;;
    i386) arch="386" ;;
    aarch64) arch="arm64" ;;
    armv5*) arch="armv5" ;;
    armv6*) arch="armv6" ;;
    armv7*) arch="armv7" ;;
  esac
  echo "${arch}"
}
uname_os_check() {
  os=$(uname_os)
  case "$os" in
    darwin) return 0 ;;
    dragonfly) return 0 ;;
    freebsd) return 0 ;;
    linux) return 0 ;;
    android) return 0 ;;
    nacl) return 0 ;;
    netbsd) return 0 ;;
    openbsd) return 0 ;;
    plan9) return 0 ;;
    solaris) return 0 ;;
    windows) return 0 ;;
  esac
  log_crit "uname_os_check '$(uname -s)' got converted to '$os' which is not a GOOS value. Please file bug at https://github.com/client9/shlib"
  return 1
}
uname_arch_check() {
  arch=$(uname_arch)
  case "$arch" in
    386) return 0 ;;
    amd64) return 0 ;;
    arm64) return 0 ;;
    armv5) return 0 ;;
    armv6) return 0 ;;
    armv7) return 0 ;;
    ppc64) return 0 ;;
    ppc64le) return 0 ;;
    mips) return 0 ;;
    mipsle) return 0 ;;
    mips64) return 0 ;;
    mips64le) return 0 ;;
    s390x) return 0 ;;
    amd64p32) return 0 ;;
  esac
  log_crit "uname_arch_check '$(uname -m)' got converted to '$arch' which is not a GOARCH value.  Please file bug report at https://github.com/client9/shlib"
  return 1
}
untar() {
  tarball=$1
  case "${tarball}" in
    *.tar.gz | *.tgz) tar --no-same-owner -xzf "${tarball}" ;;
    *.tar) tar --no-same-owner -xf "${tarball}" ;;
    *.zip) unzip "${tarball}" ;;
    *)
      log_err "untar unknown archive format for ${tarball}"
      return 1
      ;;
  esac
}
http_download_curl() {
  local_file=$1
  source_url=$2
  header=$3
  if [ -z "$header" ]; then
    code=$(curl -w '%{http_code}' -sL -o "$local_file" "$source_url")
  else
    code=$(curl -w '%{http_code}' -sL -H "$header" -o "$local_file" "$source_url")
  fi
  if [ "$code" != "200" ]; then
    log_debug "http_download_curl received HTTP status $code"
    return 1
  fi
  return 0
}
http_download_wget() {
  local_file=$1
  source_url=$2
  header=$3
  if [ -z "$header" ]; then
    wget -q -O "$local_file" "$source_url"
  else
    wget -q --header "$header" -O "$local_file" "$source_url"
  fi
}
http_download() {
  log_debug "http_download $2"
  if is_command curl; then
    http_download_curl "$@"
    return
  elif is_command wget; then
    http_download_wget "$@"
    return
  fi
  log_crit "http_download unable to find wget or curl"
  return 1
}
http_copy() {
  tmp=$(mktemp)
  http_download "${tmp}" "$1" "$2" || return 1
  body=$(cat "$tmp")
  rm -f "${tmp}"
  echo "$body"
}
github_api_download() {
  destination=$1
  endpoint=$2
  accept=$3
  headers="${tmpdir}/github-headers"
  authorization="Authorization: Bearer ${github_token}"

  # Do not let curl or wget forward the token to the asset download host.
  if is_command curl; then
    curl --disable -sS -D "$headers" -H "$authorization" -H "Accept: $accept" \
      -o "$destination" "https://api.github.com/repos/dagger/dagger/releases/$endpoint" || return 1
  else
    wget --no-config --no-verbose --server-response --max-redirect=0 \
      --header="$authorization" --header="Accept: $accept" \
      -O "$destination" "https://api.github.com/repos/dagger/dagger/releases/$endpoint" \
      2>"$headers" || test "$?" -eq 8 || return 1
  fi

  status=$(awk '/^[[:space:]]*HTTP\// {code = $2} END {print code}' "$headers")
  case "$status" in
    200) return 0 ;;
    302)
      location=$(awk 'tolower($1) == "location:" {sub(/\r$/, "", $2); url = $2} END {print url}' "$headers")
      case "$location" in
        https://*)
          if is_command curl; then
            http_download_curl "$destination" "$location" ""
          else
            http_download_wget "$destination" "$location" ""
          fi
          return
          ;;
      esac
      ;;
  esac
  log_err "GitHub Releases request failed (HTTP ${status:-unknown}): $endpoint"
  return 1
}

download_github_release() {
  if ! is_command jq; then
    log_err "Authenticated release downloads require jq; unset GH_TOKEN and GITHUB_TOKEN to use dl.dagger.io"
    return 1
  fi

  case "$DAGGER_VERSION" in
    ""|latest) endpoint=latest ;;
    *) endpoint="tags/$(jq -rn --arg tag "v$DAGGER_VERSION" '$tag | @uri')" ;;
  esac
  metadata="${tmpdir}/release.json"
  github_api_download "$metadata" "$endpoint" application/vnd.github+json
  tag=$(jq -er '.tag_name' "$metadata")
  tarball="${name}_${tag}_$(uname_os)_$(uname_arch)"
  case "$(uname_os)" in
    windows) tarball="${tarball}.zip" ;;
    *) tarball="${tarball}.tar.gz" ;;
  esac

  for asset in "$tarball" checksums.txt; do
    id=$(jq -r --arg name "$asset" '.assets[] | select(.name == $name) | .id' "$metadata")
    if [ -z "$id" ]; then
      log_err "GitHub release $tag does not contain $asset"
      return 1
    fi
    github_api_download "${tmpdir}/${asset}" "assets/$id" application/octet-stream
  done
}
hash_sha256() {
  TARGET=${1:-/dev/stdin}
  if is_command gsha256sum; then
    hash=$(gsha256sum "$TARGET") || return 1
    echo "$hash" | cut -d ' ' -f 1
  elif is_command sha256sum; then
    hash=$(sha256sum "$TARGET") || return 1
    echo "$hash" | cut -d ' ' -f 1
  elif is_command shasum; then
    hash=$(shasum -a 256 "$TARGET" 2>/dev/null) || return 1
    echo "$hash" | cut -d ' ' -f 1
  elif is_command openssl; then
    hash=$(openssl -dst openssl dgst -sha256 "$TARGET") || return 1
    echo "$hash" | cut -d ' ' -f a
  else
    log_crit "hash_sha256 unable to find command to compute sha-256 hash"
    return 1
  fi
}
hash_sha256_verify() {
  TARGET=$1
  checksums=$2
  if [ -z "$checksums" ]; then
    log_err "hash_sha256_verify checksum file not specified in arg2"
    return 1
  fi
  BASENAME=${TARGET##*/}
  want=$(grep "${BASENAME}" "${checksums}" 2>/dev/null | tr '\t' ' ' | cut -d ' ' -f 1)
  if [ -z "$want" ]; then
    log_err "hash_sha256_verify unable to find checksum for '${TARGET}' in '${checksums}'"
    return 1
  fi
  got=$(hash_sha256 "$TARGET")
  if [ "$want" != "$got" ]; then
    log_err "hash_sha256_verify checksum for '$TARGET' did not verify ${want} vs $got"
    return 1
  fi
}
cat /dev/null <<EOF
------------------------------------------------------------------------
End of functions from https://github.com/client9/shlib
------------------------------------------------------------------------
EOF

help() {
  cat <<EOF
Usage: $0

Install:
  $0

Install to <path/to/dir>:
  BIN_DIR=<path/to/dir> $0

Install specified version <vX.Y.Z>:
  DAGGER_VERSION=<vX.Y.Z> $0

For published releases, set GH_TOKEN or GITHUB_TOKEN to download from
GitHub Releases instead of dl.dagger.io (requires jq).

Install latest dev build:
  DAGGER_COMMIT=head $0
Install specified dev build <commit sha>:
  DAGGER_COMMIT=<commit sha> $0
EOF
}

fetch_version() {
  # attempt to interpret the DAGGER_VERSION as a build pointer, otherwise
  # just use it's value directly
  curl -sfL "${base}/${name}/versions/${DAGGER_VERSION}" || echo "${DAGGER_VERSION}"
}

resolve_head_commit() {
  # every main publish overwrites the files in main/head one at a time, so
  # the head archive and head checksums.txt can come from different commits.
  # checksums.txt also lists the same build under its commit sha: resolve
  # head to that commit, and download the commit's own artifacts instead.
  os="$(uname_os)"
  arch="$(uname_arch)"
  checksums=$(http_copy "${base}/${name}/main/head/checksums.txt") || return 1
  commit=$(echo "$checksums" | sed -n "s/^[0-9a-f]\{64\}  ${name}_\([0-9a-f]\{40\}\)_${os}_${arch}\..*$/\1/p" | head -n 1)
  if [ -z "$commit" ]; then
    log_err "resolve_head_commit unable to find a ${os}_${arch} commit build in ${base}/${name}/main/head/checksums.txt"
    return 1
  fi
  echo "$commit"
}

base_url() {
  os="$(uname_os)"
  arch="$(uname_arch)"
  if [ -n "$DAGGER_COMMIT" ]; then
    path="main/${DAGGER_COMMIT}"
  elif [ -n "$DAGGER_VERSION" ] && [ "$DAGGER_VERSION" != "latest" ]; then
    path="releases/$(fetch_version)"
  else
    DAGGER_VERSION="latest"
    path="releases/$(fetch_version)"
  fi
  url="${base}/${name}/${path}"
  echo "$url"
}

tarball() {
  os="$(uname_os)"
  arch="$(uname_arch)"
  if [ -n "$DAGGER_COMMIT" ]; then
    version="${DAGGER_COMMIT}"
  elif [ -n "$DAGGER_VERSION" ] && [ "$DAGGER_VERSION" != "latest" ]; then
    version="v$(fetch_version)"
  else
    DAGGER_VERSION="latest"
    version="v$(fetch_version)"
  fi
  name="${name}_${version}_${os}_${arch}"
  if [ "$os" = "windows" ]; then
    name="${name}.zip"
  else
    name="${name}.tar.gz"
  fi
  echo "$name"
}

install_shell_completion() {
  # don't prompt shell completion installations in CI
  if [ -n "$CI" ]; then
    # GitHub Actions, Travis CI, CircleCI, Cirrus CI, GitLab CI, AppVeyor, CodeShip, dsari
    return 0
  fi
  if [ -n "$BUILD_NUMBER" ]; then
    # Jenkins, TeamCity
    return 0
  fi
  if [ -n "$RUN_ID" ]; then
    # TaskCluster, dsari
    return 0
  fi

  echo "
${binexe} has built-in shell completion. This is how you can install it for:

  BASH:

    1. Ensure that you install bash-completion using your package manager.

    2. Add dagger completion to your personal bash completions dir

      mkdir -p ${XDG_DATA_HOME:-$HOME/.local/share}/bash-completion/completions
      ${binexe} completion bash > ${XDG_DATA_HOME:-$HOME/.local/share}/bash-completion/completions/dagger

  ZSH:

    1. Generate a _dagger completion script and write it to a file within your \$FPATH, e.g.:

      ${binexe} completion zsh > /usr/local/share/zsh/site-functions/_dagger

    2. Ensure that the following is present in your ~/.zshrc:

      autoload -U compinit
      compinit -i

    zsh version 5.7 or later is recommended.

  FISH:

    1. Generate a dagger.fish completion script and write it to a file within fish completions, e.g.:

      ${binexe} completion fish > ~/.config/fish/completions/dagger.fish
  "
}

clean_install_version() {
  DAGGER_VERSION=$(echo "$DAGGER_VERSION" | sed -E 's/^v+//g')
}

execute() {
  clean_install_version
  if [ "$DAGGER_COMMIT" = "head" ]; then
    DAGGER_COMMIT="$(resolve_head_commit)"
    log_debug "resolved head to commit ${DAGGER_COMMIT}"
  fi
  bin_dir="${BIN_DIR:-./bin}"
  binexe="dagger"
  github_token="${GH_TOKEN:-${GITHUB_TOKEN:-}}"

  tmpdir=$(mktemp -d)
  trap 'rm -rf "$tmpdir"' EXIT
  log_debug "downloading files into ${tmpdir}"
  if [ -n "$github_token" ] && [ -z "$DAGGER_COMMIT" ]; then
    download_github_release
  else
    base_url="$(base_url)"
    tarball="$(tarball)"
    http_download "${tmpdir}/${tarball}" "${base_url}/${tarball}"
    http_download "${tmpdir}/checksums.txt" "${base_url}/checksums.txt"
  fi
  hash_sha256_verify "${tmpdir}/${tarball}" "${tmpdir}/checksums.txt"
  (cd "${tmpdir}" && untar "${tarball}")
  test ! -d "${bin_dir}" && install -d "${bin_dir}"
  install "${tmpdir}/${binexe}" "${bin_dir}"
  log_debug "display shell completion instructions"
  install_shell_completion
  log_info "installed ${bin_dir}/${binexe}"
}

if [ "$1" = "-h" ] || [ "$1" = "--help" ]; then
  help
else
  execute
fi
