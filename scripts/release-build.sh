#!/bin/sh
# Build the release archives that install.sh and Windows users download.
#   scripts/release-build.sh VERSION OUTDIR
# Writes OUTDIR/herdrex_VERSION_OS_ARCH.tar.gz for darwin and linux on amd64
# and arm64, OUTDIR/herdrex_VERSION_windows_ARCH.zip for windows on amd64 and
# arm64 (holding herdrex.exe), and OUTDIR/checksums.txt.
set -eu

version=${1:?usage: release-build.sh VERSION OUTDIR}
out=${2:?usage: release-build.sh VERSION OUTDIR}
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for os in darwin linux; do
  for arch in amd64 arm64; do
    asset=herdrex_${version}_${os}_${arch}.tar.gz
    mkdir "$work/$os-$arch"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" \
      -o "$work/$os-$arch/herdrex" ./cmd/herdrex
    tar -czf "$out/$asset" -C "$work/$os-$arch" herdrex
    echo "built $asset"
  done
done

for arch in amd64 arm64; do
  asset=herdrex_${version}_windows_${arch}.zip
  mkdir "$work/windows-$arch"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" \
    -o "$work/windows-$arch/herdrex.exe" ./cmd/herdrex
  if command -v zip >/dev/null 2>&1; then
    (cd "$work/windows-$arch" && zip -q "$out/$asset" herdrex.exe)
  else
    python3 -c 'import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w", zipfile.ZIP_DEFLATED) as z:
    z.write(sys.argv[2], "herdrex.exe")' "$out/$asset" "$work/windows-$arch/herdrex.exe"
  fi
  echo "built $asset"
done

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum herdrex_"${version}"_*.tar.gz herdrex_"${version}"_*.zip > checksums.txt
else
  shasum -a 256 herdrex_"${version}"_*.tar.gz herdrex_"${version}"_*.zip > checksums.txt
fi
