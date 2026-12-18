#!/bin/sh
# e2e.sh [go test flags]: the end-to-end tests that need real herdr, tmux,
# hc and rex binaries: internal/e2e (data, pane and window sync between Rex
# and each of Herdr, tmux and hc, both ways), the Rex plugin, the herdr CLI
# and the SSH tunnel. Each test starts its own servers under /tmp (tmux on
# a herdrex-test-* socket) and stops them, so running servers and sessions
# are left alone.
#
# HERDR_TEST_BIN and REX_TEST_BIN name the binaries; by default herdr is the
# one on PATH and rex the one in Rex.app. A missing binary fails the run
# rather than skipping the tests.
#
#   scripts/e2e.sh
#   scripts/e2e.sh -run TestHerdrToRex ./internal/e2e
set -eu

cd "$(dirname "$0")/.."

rex_app="$HOME/Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/Rex Server.app/Contents/MacOS/rex"
HERDR_TEST_BIN=${HERDR_TEST_BIN:-$(command -v herdr || true)}
if [ -z "${REX_TEST_BIN:-}" ]; then
    if [ -x "$rex_app" ]; then
        REX_TEST_BIN=$rex_app
    else
        REX_TEST_BIN=$(command -v rex || true)
    fi
fi
[ -x "$HERDR_TEST_BIN" ] || { echo "e2e: no herdr binary; set HERDR_TEST_BIN" >&2; exit 1; }
[ -x "$REX_TEST_BIN" ] || { echo "e2e: no rex binary; set REX_TEST_BIN" >&2; exit 1; }
for tool in tmux hc; do
    command -v "$tool" >/dev/null 2>&1 || { echo "e2e: $tool is not installed" >&2; exit 1; }
done
export HERDR_TEST_BIN REX_TEST_BIN
# These point tests at servers that are already running: never here.
unset REX_TEST_SERVER HERDR_TEST_SOCKET

echo "e2e: herdr $("$HERDR_TEST_BIN" --version 2>/dev/null || echo '?'), rex $REX_TEST_BIN"
if [ $# -eq 0 ]; then
    set -- ./internal/e2e ./cmd/herdrex ./internal/backend/herdr ./pkg/herdr/cli ./pkg/rex/client
fi
exec go test -count=1 "$@"
