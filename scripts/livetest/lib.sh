# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts that source this use its variables
# Sourced by the livetest scripts.
#
# Everything they write goes under $WORK (HERDREX_LIVETEST_DIR, default
# $TMPDIR/herdrex-livetest): the herdrex and liveprobe builds, logs, a Rex
# home for the rex CLI, and XDG_STATE_HOME, so that `herdrex ls` and your own
# bridges never see these runs. Bridges get ports other than 7388.

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
tmp=${TMPDIR:-/tmp}
WORK=${HERDREX_LIVETEST_DIR:-${tmp%/}/herdrex-livetest}
mkdir -p "$WORK/state" "$WORK/rexhome" "$WORK/logs"
# SHELL=/bin/sh keeps your shell's rc files (prompts, mise trust questions)
# out of the panes these tests type into.
export XDG_STATE_HOME="$WORK/state" SHELL=/bin/sh
HERDREX="$WORK/herdrex"
PROBE="$WORK/liveprobe"
TUIPROBE="$WORK/tuiprobe"

REX_APP_CLI="$HOME/Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex"
REX=${REX:-$(command -v rex || echo "$REX_APP_CLI")}

# The container that container.sh runs.
CTR_PORT=${CTR_PORT:-2222}
CTR_SSH="-p $CTR_PORT -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR hx@127.0.0.1"
CTR_REMOTE="--remote ssh://hx@127.0.0.1:$CTR_PORT --ssh-option StrictHostKeyChecking=no --ssh-option UserKnownHostsFile=/dev/null --ssh-option LogLevel=ERROR"

build() {
	(cd "$ROOT" && go build -o "$HERDREX" ./cmd/herdrex && go build -o "$PROBE" ./tools/liveprobe && go build -o "$TUIPROBE" ./tools/tuiprobe)
}

# rexcli PORT ARGS...: the rex CLI against the bridge on PORT alone.
rexcli() {
	port=$1
	shift
	env -u REX_SERVER -u REX_SESSION -u REX_BLOCK -u REX_CLIENT -u REX_CONFIG HOME="$WORK/rexhome" \
		"$REX" --autostart=false --color=never -S "127.0.0.1:$port" "$@"
}

# start LOG ARGS...: run herdrex ARGS in the background; sets $pid.
start() {
	log=$1
	shift
	"$HERDREX" "$@" --notify=false >"$log" 2>&1 &
	pid=$!
}

# stop: Ctrl+C the bridge started by start, wait for it; sets $code.
stop() {
	kill -INT "$pid" 2>/dev/null
	i=0
	while kill -0 "$pid" 2>/dev/null && [ $i -lt 100 ]; do
		sleep 0.2
		i=$((i + 1))
	done
	if kill -0 "$pid" 2>/dev/null; then
		echo "  herdrex did not stop on Ctrl+C"
		kill -9 "$pid"
	fi
	wait "$pid"
	code=$?
}

# tail_log LOG: the end of a bridge log, without its QR codes.
tail_log() {
	grep -v -E '█|▀|▄' "$1" | tail -8 | sed 's/^/  | /'
}
