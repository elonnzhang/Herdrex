#!/bin/sh
# Stop hook: when Go files changed (in the working tree, or on this branch
# since main), builds everything and vets, gofmt-checks and tests the changed
# packages. A failure blocks the stop once and hands the output to the agent;
# on the retry (stop_hook_active) it lets the agent stop, so it never loops.
# The full check is scripts/check.sh.
input=$(cat)
if command -v jq >/dev/null 2>&1 &&
	[ "$(printf '%s' "$input" | jq -r '.stop_hook_active // false')" = true ]; then
	exit 0
fi
cd "${CLAUDE_PROJECT_DIR:-.}" || exit 0

changed=$({
	git diff --name-only HEAD
	git ls-files --others --exclude-standard
	if [ "$(git rev-parse --abbrev-ref HEAD)" != main ]; then
		git diff --name-only main...HEAD 2>/dev/null
	fi
} | grep '\.go$' | sort -u)
[ -n "$changed" ] || exit 0

files="" pkgs=""
for f in $changed; do
	[ -f "$f" ] || continue
	case $f in */testdata/*) continue ;; esac
	files="$files $f"
	pkgs="$pkgs ./$(dirname "$f")"
done
[ -n "$pkgs" ] || exit 0
pkgs=$(printf '%s\n' $pkgs | sort -u)

out=$(mktemp)
trap 'rm -f "$out"' EXIT
# shellcheck disable=SC2086 # word splitting is the point
if {
	go build ./... &&
		unformatted=$(gofmt -l $files) &&
		{ [ -z "$unformatted" ] || { echo "gofmt -w these files:"; echo "$unformatted"; false; }; } &&
		go vet $pkgs &&
		go test $pkgs
} >"$out" 2>&1; then
	exit 0
fi
{
	echo "Stop check failed (go build ./..., gofmt, go vet and go test on the changed packages):"
	grep -v -E '^(ok|\?) ' "$out" | tail -60
	echo "Fix it. If the failure is in files another session is editing, say so and stop."
} >&2
exit 2
