#!/bin/sh
# Release herdrex vX.Y.Z and point the Homebrew tap at it.
#
#   scripts/release.sh vX.Y.Z [TAP_DIR]     # TAP_DIR defaults to ~/g/homebrew-tap
#   DRY_RUN=1 scripts/release.sh vX.Y.Z     # print each step instead of running it
#
# It refuses a dirty tree, a branch other than main, a main that is not ahead
# of or equal to origin/main, a tag that exists, and a version that is not
# the next one after the newest tag. Then: scripts/check.sh, push main, tag
# and push the tag, wait for the release workflow, check that the Release's
# darwin archive prints the tag, bump the tap with scripts/bump-tap.sh, run
# brew style, and commit and push the tap. A prerelease tag (with a "-")
# skips the tap.
set -eu

tag=${1:?usage: release.sh vX.Y.Z [TAP_DIR]}
tap=${2:-$HOME/g/homebrew-tap}
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"

run() {
  if [ "${DRY_RUN:-}" = 1 ]; then
    printf '+ %s\n' "$*"
  else
    "$@"
  fi
}
die() { echo "release.sh: $*" >&2; exit 1; }

case $tag in
v[0-9]*.[0-9]*.[0-9]*) ;;
*) die "$tag is not vX.Y.Z" ;;
esac
[ "$(git branch --show-current)" = main ] || die "not on main"
[ -z "$(git status --porcelain)" ] || die "the tree has changes; commit or set them aside first"
git rev-parse -q --verify "refs/tags/$tag" >/dev/null && die "$tag exists"
git fetch -q origin
git merge-base --is-ancestor origin/main HEAD || die "origin/main has commits main lacks"

latest=$(git tag --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1)
next_patch=$(echo "${latest#v}" | awk -F. '{printf "v%d.%d.%d", $1, $2, $3 + 1}')
next_minor=$(echo "${latest#v}" | awk -F. '{printf "v%d.%d.0", $1, $2 + 1}')
next_major=$(echo "${latest#v}" | awk -F. '{printf "v%d.0.0", $1 + 1}')
base=${tag%%-*}
case $base in
"$next_patch" | "$next_minor" | "$next_major") ;;
*) die "$tag does not follow $latest (want $next_patch, $next_minor or $next_major)" ;;
esac

run sh scripts/check.sh
run git push origin main
run git tag -a "$tag" -m "herdrex $tag"
run git push origin "$tag"

if [ "${DRY_RUN:-}" != 1 ]; then
  sleep 5
  id=$(gh run list --workflow release.yml --branch "$tag" --limit 1 --json databaseId -q '.[0].databaseId')
  [ -n "$id" ] || die "no release workflow run for $tag"
  gh run watch "$id" --exit-status >/dev/null || die "the release workflow failed: gh run view $id"
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
  gh release download "$tag" -p "herdrex_${tag}_darwin_${arch}.tar.gz" -p checksums.txt -D "$work"
  (cd "$work" && shasum -a 256 -c checksums.txt --ignore-missing >/dev/null && tar -xzf herdrex_*.tar.gz)
  got=$(find "$work" -name herdrex -type f -exec {} --version \;)
  [ "$got" = "herdrex version $tag" ] || die "the archive prints '$got'"
fi

case $tag in
*-*) echo "prerelease $tag: the Homebrew tap stays as it is"; exit 0 ;;
esac
[ -d "$tap/.git" ] || die "no tap checkout at $tap"
run git -C "$tap" pull -q --ff-only
run sh scripts/bump-tap.sh "$tap" "$tag"
if [ "${DRY_RUN:-}" != 1 ]; then
  changed=$(git -C "$tap" diff --numstat | awk '{print $3}')
  [ "$changed" = Formula/herdrex.rb ] || die "the tap changed more than Formula/herdrex.rb: $changed"
fi
run brew style "$tap/Formula/herdrex.rb"
run git -C "$tap" commit -qam "Update herdrex to ${tag#v}"
run git -C "$tap" push -q origin main
echo "released $tag"
