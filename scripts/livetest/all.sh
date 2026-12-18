#!/bin/sh
# all.sh [local] [container] [gui] [ssh]: the live test matrix, against
# throwaway servers only. With no argument it runs local and container.
#
#   local      tmux, Herdr and hc started with --new on this machine:
#              liveprobe, then the rex CLI; then, for tmux and Herdr, btop
#              in three panes (tui.sh).
#   container  the same through `herdrex BACKEND --remote` to the container that
#              container.sh runs (start it first).
#   gui        Rex.app through LCU against the container's three backends,
#              one after another on port 7399; needs an unlocked screen.
#              GUI_ARGS goes to gui_test.py, such as GUI_ARGS=--remove-host.
#   ssh        `herdrex --remote ssh://HOST --new` (Herdr) for each HOST in SSH_HOSTS,
#              and tmux there too if TMUX_SSH_HOSTS lists it.
#
# It never touches your running Herdr, hc, tmux, Rex server or bridges: each
# bridge serves a server it starts itself, on ports 7391-7399.
. "$(dirname "$0")/lib.sh"
D="$ROOT/scripts/livetest"
[ $# -eq 0 ] && set -- local container
build || exit 1
failed=""
run() {
	"$@" || failed="$failed
  $*"
}
for part in "$@"; do
	case $part in
	local)
		run "$D/probe.sh" tmux 7391 tmux --new
		run "$D/probe.sh" herdr 7392 --new
		run "$D/probe.sh" hc 7393 hc --new
		run "$D/rex_cli.sh" tmux 7391 tmux --new
		run "$D/rex_cli.sh" herdr 7392 --new
		run "$D/rex_cli.sh" hc 7393 hc --new
		run "$D/tui.sh" tmux 7391 tmux --new
		run "$D/tui.sh" herdr 7392 --new
		;;
	container)
		"$D/container.sh" status >/dev/null || { echo "container not running: scripts/livetest/container.sh up" >&2; exit 1; }
		# shellcheck disable=SC2086
		{
			run "$D/probe.sh" ctr-tmux 7396 tmux $CTR_REMOTE --new
			run "$D/probe.sh" ctr-herdr 7397 $CTR_REMOTE --new
			run "$D/probe.sh" ctr-hc 7398 hc $CTR_REMOTE
			run "$D/rex_cli.sh" ctr-tmux 7396 tmux $CTR_REMOTE --new
			run "$D/rex_cli.sh" ctr-herdr 7397 $CTR_REMOTE --new
			run "$D/rex_cli.sh" ctr-hc 7398 hc $CTR_REMOTE
		}
		;;
	gui)
		"$D/container.sh" status >/dev/null || { echo "container not running: scripts/livetest/container.sh up" >&2; exit 1; }
		# shellcheck disable=SC2086
		{
			run "$D/gui.sh" ctr-herdr $CTR_REMOTE --new
			run "$D/gui.sh" ctr-tmux tmux $CTR_REMOTE --new
			run "$D/gui.sh" ctr-hc hc $CTR_REMOTE
		}
		;;
	ssh)
		for h in ${SSH_HOSTS:-}; do
			run "$D/probe.sh" "ssh-$h" 7394 --remote "ssh://$h" --new
		done
		for h in ${TMUX_SSH_HOSTS:-}; do
			run "$D/probe.sh" "ssh-tmux-$h" 7395 tmux --remote "ssh://$h" --new
		done
		;;
	*)
		echo "unknown part $part: local, container, gui or ssh" >&2
		exit 2
		;;
	esac
done
echo
if [ -n "$failed" ]; then
	echo "FAILED:$failed"
	echo "logs: $WORK/logs"
	exit 1
fi
echo "ALL PASS (logs: $WORK/logs)"
