Leave running Rex and Herdr servers and sessions alone. Run live tests (`scripts/livetest`), push releases, or change the Homebrew tap only on explicit request.
Use an isolated Rex config for plugin tests.
Several agent sessions may edit this checkout at once: stage only your own hunks.
Release with `scripts/release.sh vX.Y.Z` when asked; it also bumps the Homebrew tap.

## Testing

- `sh scripts/check.sh` must pass before every commit: build, vet, gofmt, `go test -race ./...`, shellcheck. It takes about 20 seconds and CI runs the same script.
- `scripts/e2e.sh` runs the end-to-end tests against real herdr, tmux, hc and rex binaries, including `internal/e2e`'s sync journeys between Rex and each backend. Each test starts its own servers under /tmp, so it is safe to run. Run it after changing a backend, the Rex plugin, or the herdr, tmux, hc or Rex protocol code.
- To fix a bug, first write a test that reproduces it and watch it fail, then fix it. Give tests concrete inputs and expected outputs, not values copied from what the code returns.
- Don't change `internal/e2e`, `scripts/livetest` or `internal/architecture_test.go` to make a change pass. If one fails, find out whether the test or the code is wrong and ask before editing the test.
- A test that fails only sometimes is a bug. Wait for a condition, not a fixed sleep.
