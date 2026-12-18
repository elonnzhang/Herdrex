#!/bin/sh
# tui.sh NAME PORT ARGS...: start `herdrex ARGS --port PORT`, run tuiprobe
# against it (a full-screen program in the third of three panes: its size
# holds still, each change of the window resizes it once, and after the
# window is resized and back, the terminal stream drew what the pane shows),
# then Ctrl+C it and check that it exits 0. The
# program is btop, or TUI_PROGRAM; without it the test is skipped. Run build
# first, or through all.sh.
#
#   scripts/livetest/tui.sh tmux 7391 tmux --new
. "$(dirname "$0")/lib.sh"
name=$1 port=$2
shift 2
prog=${TUI_PROGRAM:-btop}
echo "== tui $name: herdrex $* --port $port, $prog"
if ! command -v "$prog" >/dev/null; then
	echo "  SKIP: $prog is not installed"
	exit 0
fi
log="$WORK/logs/tui-$name.log"
start "$log" "$@" --port "$port"
"$TUIPROBE" -run "$prog" "http://127.0.0.1:$port"
probe=$?
stop
echo "  herdrex exit=$code"
[ $probe -eq 0 ] && [ $code -eq 0 ] && echo "  PASS" && exit 0
tail_log "$log"
echo "  FAIL"
exit 1
