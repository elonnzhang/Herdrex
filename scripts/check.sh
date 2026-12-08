#!/bin/sh
set -eu

unset REX_TEST_SERVER HERDR_TEST_SOCKET HERDR_TEST_BIN REX_TEST_BIN

go build ./...
go vet ./...
go test ./...

for script in scripts/*.sh install.sh; do
    sh -n "$script"
done

if command -v luajit >/dev/null 2>&1; then
    luajit -bl plugin/init.lua >/dev/null
fi
