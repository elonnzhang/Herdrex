#!/bin/sh
# rex_cli.sh NAME PORT ARGS...: start `herdrex ARGS --port PORT` and drive it
# with the real rex CLI (an isolated Rex home, no autostart): ls, new, send,
# send-key, capture, split, session rename, kill. Then Ctrl+C it and check
# that it exits 0. Run build first, or through all.sh.
#
#   scripts/livetest/rex_cli.sh herdr 7392 --new
. "$(dirname "$0")/lib.sh"
name=$1 port=$2
shift 2
log="$WORK/logs/rex-$name.log"
echo "== rex CLI $name: herdrex $* --port $port"
start "$log" "$@" --port "$port"
ok=1
fail() {
	echo "  FAIL $1"
	ok=0
}
step() {
	label=$1
	shift
	if out=$("$@" 2>&1); then echo "  ok   $label"; else fail "$label: $out"; fi
}

i=0
until rexcli "$port" ls >/dev/null 2>&1; do
	i=$((i + 1))
	if [ $i -gt 150 ] || ! kill -0 "$pid" 2>/dev/null; then break; fi
	sleep 0.4
done
step "rex ls" rexcli "$port" ls
json=$(rexcli "$port" new hxrex --json 2>&1) || fail "rex new: $json"
sid=$(printf '%s' "$json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])' 2>/dev/null)
blk=$(printf '%s' "$json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["initial_windows"][0]["block_ids"][0])' 2>/dev/null)
[ -n "$blk" ] && echo "  ok   rex new: session $sid"
step "rex send" rexcli "$port" send -s "$sid" -b "$blk" 'echo rex_$((6*7)) on $(uname -n)'
step "rex send-key Enter" rexcli "$port" send-key -s "$sid" -b "$blk" Enter
seen=""
i=0
while [ $i -lt 40 ]; do
	cap=$(rexcli "$port" capture -s "$sid" -b "$blk" --trim 2>&1)
	seen=$(printf '%s\n' "$cap" | grep -v echo | grep 'rex_42 on' | head -1)
	[ -n "$seen" ] && break
	sleep 0.25
	i=$((i + 1))
done
if [ -n "$seen" ]; then echo "  ok   rex capture: $seen"; else fail "rex capture: $cap"; fi
step "rex split" rexcli "$port" split -s "$sid" -b "$blk" --split right --focus=false
step "rex session rename" rexcli "$port" session rename "$sid" hxrex-renamed
if rexcli "$port" ls 2>&1 | grep -q hxrex-renamed; then echo "  ok   rex ls shows hxrex-renamed"; else fail "rex ls does not show hxrex-renamed"; fi
step "rex kill" rexcli "$port" kill "$sid"

stop
echo "  herdrex exit=$code"
[ $ok -eq 1 ] && [ $code -eq 0 ] && echo "  PASS" && exit 0
tail_log "$log"
echo "  FAIL"
exit 1
