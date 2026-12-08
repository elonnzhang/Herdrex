#!/bin/sh
# Point the herdrex formula of a homebrew-tap checkout at a release tag.
#
#   scripts/bump-tap.sh TAP_DIR TAG       # e.g. ~/g/homebrew-tap v0.0.8
#
# The formula builds from the tag's source archive, so only its url and
# sha256 change; everything else in Formula/herdrex.rb stays as written by
# hand. The sha256 is of the archive GitHub serves for the tag. Prints the
# new version, or fails without touching the formula.
set -eu

tap=${1:?usage: bump-tap.sh TAP_DIR TAG}
tag=${2:?usage: bump-tap.sh TAP_DIR TAG}
case $tag in
v[0-9]*) ;;
*) echo "bump-tap.sh: $tag is not a v tag" >&2; exit 2 ;;
esac
formula=$tap/Formula/herdrex.rb
[ -f "$formula" ] || { echo "bump-tap.sh: no $formula" >&2; exit 2; }

url=https://github.com/elonnzhang/herdrex/archive/refs/tags/$tag.tar.gz
tmp=$(mktemp)
trap 'rm -f "$tmp" "$tmp.rb"' EXIT
# No --retry: with it, curl 8.14 exits 0 after a 404.
curl -fsSL --max-time 120 "$url" -o "$tmp"
tar -tzf "$tmp" >/dev/null 2>&1 || { echo "bump-tap.sh: $url is not a gzip tar archive" >&2; exit 1; }
if command -v sha256sum >/dev/null; then
  sum=$(sha256sum "$tmp" | cut -d' ' -f1)
else
  sum=$(shasum -a 256 "$tmp" | cut -d' ' -f1)
fi

sed -e "s|^  url \".*\"$|  url \"$url\"|" \
  -e "s|^  sha256 \".*\"$|  sha256 \"$sum\"|" "$formula" >"$tmp.rb"
grep -q "^  url \"$url\"$" "$tmp.rb" && grep -q "^  sha256 \"$sum\"$" "$tmp.rb" ||
  { echo "bump-tap.sh: $formula has no top-level url and sha256 lines" >&2; exit 1; }
cat "$tmp.rb" >"$formula"
echo "${tag#v}"
