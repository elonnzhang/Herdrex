#!/bin/sh
# Install or update herdrex from its GitHub Releases:
#
#   curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh
#
# Run it again to update. Environment:
#   HERDREX_VERSION        release tag to install, such as v0.1.0 (default: the latest)
#   HERDREX_INSTALL_DIR    where to put the binary (default: the directory of the
#                          herdrex already on PATH, else /usr/local/bin if writable,
#                          else ~/.local/bin). A herdrex installed by Homebrew
#                          is left alone: update it with brew upgrade.
#   HERDREX_DOWNLOAD_BASE  URL of the directory that holds the archives and
#                          checksums.txt (default: the release's download URL)
#   HERDREX_NO_RESTART     set to 1 to skip restarting running --daemon bridges
set -eu

repo=elonnzhang/Herdrex

say() { printf '%s\n' "$*"; }
warn() { printf 'install.sh: %s\n' "$*" >&2; }
die() { warn "$*"; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is required"; }
# A slow or stalled connection fails after a few retries instead of hanging.
fetch() { curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 2 "$@"; }

need curl
need tar
need awk

case $(uname -s) in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) die "unsupported system $(uname -s); build from source: go install github.com/elonnzhang/herdrex/cmd/herdrex@latest" ;;
esac
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) die "unsupported architecture $(uname -m)" ;;
esac

version=${HERDREX_VERSION:-}
if [ -z "$version" ]; then
  final=$(fetch -I -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
    die "cannot reach github.com"
  version=${final##*/}
  case $version in
    v[0-9]*) ;;
    *) die "$repo has no release yet; set HERDREX_VERSION, or build from source" ;;
  esac
fi

# brewed says whether the file at $1 is, through any symlinks, in a Homebrew Cellar.
brewed() {
  p=$1 n=0
  while [ -L "$p" ] && [ $n -lt 40 ]; do
    t=$(readlink "$p")
    case $t in
      /*) p=$t ;;
      *) p=$(dirname "$p")/$t ;;
    esac
    n=$((n + 1))
  done
  case $p in */Cellar/*) return 0 ;; esac
  return 1
}
refuse_brew() {
  die "$1 is installed by Homebrew; update it with: brew upgrade elonnzhang/tap/herdrex (or set HERDREX_INSTALL_DIR to install a separate copy elsewhere)"
}

dir=${HERDREX_INSTALL_DIR:-}
if [ -z "$dir" ]; then
  found=$(command -v herdrex 2>/dev/null || true)
  if [ -n "$found" ] && brewed "$found"; then
    refuse_brew "$found"
  fi
  if [ -n "$found" ] && [ -w "$(dirname "$found")" ]; then
    dir=$(dirname "$found")
  elif [ -w /usr/local/bin ]; then
    dir=/usr/local/bin
  else
    dir=$HOME/.local/bin
  fi
fi
mkdir -p "$dir" 2>/dev/null || true
[ -w "$dir" ] || die "$dir is not writable; set HERDREX_INSTALL_DIR to a directory you can write, or run with sudo"
if brewed "$dir/herdrex"; then
  refuse_brew "$dir/herdrex"
fi

# Where install.sh records what it installed, so that herdrex update can run it again.
marker=${XDG_STATE_HOME:-$HOME/.local/state}/herdrex/install-path
record() {
  mkdir -p "$(dirname "$marker")" && printf '%s\n' "$dir/herdrex" >"$marker" ||
    warn "could not write $marker; herdrex update will ask for --channel"
}

# hrx is a short alias for herdrex, kept beside it as a relative symlink.
link_alias() {
  ln -sf herdrex "$dir/hrx"
}

restart_daemons() {
  [ "${HERDREX_NO_RESTART:-}" = "1" ] && return 0
  if "$dir/herdrex" restart --quiet-empty --dry-run >/dev/null 2>&1; then
    "$dir/herdrex" restart --outdated --quiet-empty ||
      warn "not every running daemon bridge restarted; run: $dir/herdrex restart"
  else
    say "a herdrex that is already running keeps the old version until you restart it"
  fi
}

installed=
if [ -x "$dir/herdrex" ]; then
  installed=$("$dir/herdrex" --version 2>/dev/null | awk '{ print $NF }') || installed=
fi
if [ "$installed" = "$version" ]; then
  say "herdrex $version is already installed in $dir"
  link_alias
  record
  restart_daemons
  exit 0
fi

base=${HERDREX_DOWNLOAD_BASE:-https://github.com/$repo/releases/download/$version}
asset=herdrex_${version}_${os}_${arch}.tar.gz
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

say "downloading herdrex $version for $os/$arch"
fetch -o "$tmp/$asset" "$base/$asset" || die "cannot download $base/$asset"
fetch -o "$tmp/checksums.txt" "$base/checksums.txt" || die "cannot download $base/checksums.txt"

want=$(awk -v f="$asset" '$2 == f { print $1 }' "$tmp/checksums.txt")
[ -n "$want" ] || die "checksums.txt has no entry for $asset"
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$asset" | awk '{ print $1 }')
elif command -v shasum >/dev/null 2>&1; then
  got=$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')
else
  die "sha256sum or shasum is required to verify the download"
fi
[ "$got" = "$want" ] || die "checksum mismatch for $asset (got $got, want $want)"

tar -xzf "$tmp/$asset" -C "$tmp" herdrex
chmod 755 "$tmp/herdrex"
# Copy beside the target and rename, so a running herdrex is never half-written.
cp "$tmp/herdrex" "$dir/.herdrex.new.$$"
mv -f "$dir/.herdrex.new.$$" "$dir/herdrex"
link_alias
record

say "installed herdrex $version to $dir/herdrex"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) warn "$dir is not on PATH; add it, for example: export PATH=\"$dir:\$PATH\"" ;;
esac
other=$(command -v herdrex 2>/dev/null || true)
if [ -n "$other" ] && [ "$other" != "$dir/herdrex" ]; then
  warn "another herdrex comes first on PATH: $other"
fi
restart_daemons
