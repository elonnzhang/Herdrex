#!/bin/sh
# probe.sh NAME PORT ARGS...: start `herdrex ARGS --port PORT`, run liveprobe
# against it (a session, a shell round trip, pwd, list_dir), then Ctrl+C it
# and check that it exits 0. Run build first, or through all.sh.
#
#   scripts/livetest/probe.sh tmux 7391 tmux --new
#   scripts/livetest/probe.sh ctr-hc 7398 hc --remote ssh://hx@127.0.0.1:2222
. "$(dirname "$0")/lib.sh"
name=$1 port=$2
shift 2
log="$WORK/logs/probe-$name.log"
echo "== probe $name: herdrex $* --port $port"
start "$log" "$@" --port "$port"
"$PROBE" "http://127.0.0.1:$port"
probe=$?
stop
echo "  herdrex exit=$code"
[ $probe -eq 0 ] && [ $code -eq 0 ] && echo "  PASS" && exit 0
tail_log "$log"
echo "  FAIL"
exit 1
