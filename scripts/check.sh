#!/bin/sh
# check.sh: the one-step check for every change. Builds, vets, checks
# formatting, runs the tests under the race detector and checks the shell
# scripts. It never starts a live server: see scripts/e2e.sh and
# scripts/livetest for those.
#
# In CI (CI set) the tools some tests skip without are required, so that a
# missing tmux or luajit fails the check instead of skipping tests quietly.
set -eu

unset REX_TEST_SERVER HERDR_TEST_SOCKET HERDR_TEST_BIN REX_TEST_BIN

if [ -n "${CI:-}" ]; then
    for tool in tmux luajit shellcheck; do
        command -v "$tool" >/dev/null 2>&1 || {
            echo "check: $tool is not installed; CI needs it" >&2
            exit 1
        }
    done
fi

go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build ./...
go vet ./...

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
    echo "check: gofmt -w these files:" >&2
    echo "$unformatted" >&2
    exit 1
fi

go test -race ./...

for script in scripts/*.sh scripts/livetest/*.sh .claude/hooks/*.sh install.sh; do
    sh -n "$script"
done

if command -v shellcheck >/dev/null 2>&1; then
    shellcheck -S warning scripts/*.sh .claude/hooks/*.sh install.sh
    (cd scripts/livetest && shellcheck -x -S warning ./*.sh)
fi

if command -v luajit >/dev/null 2>&1; then
    luajit -bl plugin/init.lua >/dev/null
fi
