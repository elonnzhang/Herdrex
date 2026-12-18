#!/bin/sh
# container.sh up|down|status: a Debian container to serve over SSH, with
# tmux 3.3, Perl, herdr and herdr-core (as hc) for user hx, on
# 127.0.0.1:$CTR_PORT (2222). Needs docker (OrbStack works), and Linux builds
# of herdr and herdr-core for the container's architecture:
#
#   HERDR_LINUX=~/Downloads/herdr HC_LINUX=~/Downloads/herdr-core scripts/livetest/container.sh up
#
# `up` also starts an hc server in it, for `herdrex hc --remote`. Your first SSH
# public key in ~/.ssh logs in.
. "$(dirname "$0")/lib.sh"
NAME=herdrex-test-remote
IMAGE=herdrex-test-remote

case ${1:-} in
up)
	: "${HERDR_LINUX:?set HERDR_LINUX to a Linux herdr binary}"
	: "${HC_LINUX:?set HC_LINUX to a Linux herdr-core binary}"
	key=$(ls "$HOME"/.ssh/id_*.pub 2>/dev/null | head -1)
	[ -n "$key" ] || { echo "no ~/.ssh/id_*.pub" >&2; exit 1; }
	ctx="$WORK/container"
	rm -rf "$ctx" && mkdir -p "$ctx"
	cp "$ROOT/scripts/livetest/container/Dockerfile" "$ctx/"
	cp "$key" "$ctx/authorized_keys"
	cp "$HERDR_LINUX" "$ctx/herdr"
	cp "$HC_LINUX" "$ctx/herdr-core"
	docker build -q -t "$IMAGE" "$ctx" >/dev/null
	docker rm -f "$NAME" >/dev/null 2>&1
	docker run -d --name "$NAME" -p "127.0.0.1:$CTR_PORT:22" "$IMAGE" >/dev/null
	i=0
	# shellcheck disable=SC2086
	until ssh $CTR_SSH true 2>/dev/null; do
		i=$((i + 1))
		[ $i -gt 50 ] && { echo "sshd in $NAME did not come up" >&2; exit 1; }
		sleep 0.2
	done
	# shellcheck disable=SC2086
	ssh $CTR_SSH 'PATH=$HOME/.local/bin:$PATH; hc server start >/dev/null 2>&1 </dev/null; hc ls >/dev/null' ||
		{ echo "hc server did not start in $NAME" >&2; exit 1; }
	echo "$NAME up: ssh $CTR_SSH"
	;;
down)
	docker rm -f "$NAME" >/dev/null && echo "$NAME removed"
	;;
status)
	docker ps --filter "name=^$NAME\$" --format '{{.Names}} {{.Status}}' | grep . || { echo "$NAME not running"; exit 1; }
	;;
*)
	echo "usage: $0 up|down|status" >&2
	exit 2
	;;
esac
