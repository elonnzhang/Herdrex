#!/bin/sh
# Follow the Rex server REX_BIN: export its API schema from a throwaway server
# with its own HOME, refresh pkg/rex/api/rex-help.json, and regenerate
# pkg/rex/{api,client,server} and internal/backend aliases for its version.
#
# Usage: tools/apidoc/update-rex.sh REX_BIN
#
# The running Rex server is left alone. The lowest API revision served comes
# from rex.APIMinRevision in pkg/rex/rex.go; raise rex.APIRevision there by
# hand when the new server's revision is higher.
#
# It also records the API revision history in docs/ref/rex-revisions.{json,md}
# from the Rex app, which carries it and the server does not: REX_APP names
# the app's executable, /Applications/Rex.app/Contents/MacOS/Rex by default.
# And it records the Rex Server entries of the public changelog in
# docs/ref/rex-changelog.md; REX_CHANGELOG=0 skips the download.
set -eu

[ $# -eq 1 ] || { sed -n 2,16p "$0"; exit 2; }
rex=$1
# A relative path with a slash is relative to where the script was run.
case $rex in
*/*) case $rex in /*) ;; *) rex=$(pwd)/$rex ;; esac ;;
esac
cd "$(dirname "$0")/../.."

# Not mktemp's default: Unix socket paths must stay under 104 bytes on macOS.
dir=$(mktemp -d /tmp/rexapi.XXXX)
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

(
	for v in $(env | sed -n 's/^\(REX_[A-Za-z0-9_]*\)=.*/\1/p; s/^\(XDG_[A-Za-z0-9_]*\)=.*/\1/p'); do
		unset "$v"
	done
	mkdir -p "$dir/home" "$dir/cfg" "$dir/state" "$dir/cache"
	: >"$dir/init.lua"
	export HOME="$dir/home" TMPDIR="$dir/" SHELL=/bin/sh \
		XDG_CONFIG_HOME="$dir/cfg" XDG_STATE_HOME="$dir/state" XDG_CACHE_HOME="$dir/cache"

	"$rex" server run --restore=false --config "$dir/init.lua" >"$dir/rex.log" 2>&1 &
	pid=$!
	trap 'kill -TERM $pid 2>/dev/null || true; wait $pid 2>/dev/null || true' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	i=0
	until "$rex" --autostart=false server status --json >/dev/null 2>&1; do
		i=$((i + 1))
		if [ $i -ge 100 ]; then
			cat "$dir/rex.log" >&2
			echo "update-rex: throwaway server did not start" >&2
			exit 1
		fi
		sleep 0.2
	done
	"$rex" --autostart=false api call server.version >"$dir/version.json"
	"$rex" --autostart=false api list --json >"$dir/api.json"
)

field() { python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1])).get(sys.argv[2], ""))' "$dir/version.json" "$1"; }
version=$(field rex_version)
commit=$(field commit)
revision=$(field api_revision)
min=$(sed -n 's/^[[:space:]]*APIMinRevision[[:space:]]*=[[:space:]]*\([0-9][0-9]*\).*/\1/p' pkg/rex/rex.go)
echo "update-rex: Rex $version ($commit), API revisions $min..$revision"

python3 -I tools/apidoc/gen.py --bridge-help "$dir/api.json" pkg/rex/api/rex-help.json
python3 -I tools/apidoc/gogen.py --rex-version "$version" --rex-commit "$commit" \
	--api-revision "$revision" --api-min-revision "$min" \
	--backend-aliases internal/backend \
	pkg/rex/api/rex-help.json pkg/rex
gofmt -w pkg/rex internal/backend

app=${REX_APP:-/Applications/Rex.app/Contents/MacOS/Rex}
if [ -x "$app" ]; then
	python3 -I tools/apidoc/rex-revisions.py "$app" docs/ref
else
	echo "update-rex: no Rex app at $app, so docs/ref/rex-revisions.* is unchanged; set REX_APP" >&2
fi

if [ "${REX_CHANGELOG:-1}" != 0 ]; then
	python3 -I tools/apidoc/rex-changelog.py docs/ref ||
		echo "update-rex: could not record the changelog; docs/ref/rex-changelog.md is unchanged" >&2
fi
