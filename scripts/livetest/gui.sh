#!/bin/sh
# gui.sh NAME ARGS...: start `herdrex ARGS` on port $GUI_PORT (7399), drive
# Rex.app against it with gui_test.py (LCU computer use), then Ctrl+C it.
# GUI_ARGS goes to gui_test.py. Every run uses the same port, so Rex.app
# keeps one test host, 127.0.0.1, and reconnects to whichever bridge serves
# it.
#
#   scripts/livetest/gui.sh ctr-herdr --remote ssh://hx@127.0.0.1:2222 --new
#   GUI_ARGS=--remove-host scripts/livetest/gui.sh tmux tmux --new
. "$(dirname "$0")/lib.sh"
GUI_PORT=${GUI_PORT:-7399}
name=$1
shift
log="$WORK/logs/gui-$name.log"
echo "== Rex.app $name: herdrex $* --port $GUI_PORT"
start "$log" "$@" --port "$GUI_PORT"
i=0
until rexcli "$GUI_PORT" ls >/dev/null 2>&1; do
	i=$((i + 1))
	if [ $i -gt 150 ] || ! kill -0 "$pid" 2>/dev/null; then break; fi
	sleep 0.4
done
# The bridge must serve before Rex.app is driven: with it gone, LCU would
# click through the user's own Rex.app hosts.
if ! { kill -0 "$pid" 2>/dev/null && rexcli "$GUI_PORT" ls >/dev/null 2>&1; }; then
	stop
	tail_log "$log"
	echo "  FAIL"
	exit 1
fi
# shellcheck disable=SC2086
REX="$REX" python3 "$ROOT/scripts/livetest/gui_test.py" --url "http://127.0.0.1:$GUI_PORT" \
	--shots "$WORK/shots-$name" ${GUI_ARGS:-}
gui=$?
stop
echo "  herdrex exit=$code"
[ $gui -eq 0 ] && [ $code -eq 0 ] && echo "  PASS" && exit 0
tail_log "$log"
echo "  FAIL"
exit 1
