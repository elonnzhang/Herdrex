# Contributing to Herdrex

Bug reports and pull requests are welcome. This page describes how changes get into `main`.

## Report a bug

Open an issue with the bug report form. Include:

- `herdrex --version` and how you installed it (Homebrew, `install.sh`, `go install`, or a source build).
- The backend: Herdr (`herdrex`), herdr-core (`herdrex hc`), tmux (`herdrex tmux`), or one of them over `--remote`.
- Your Rex version and OS.
- The command you ran, what you expected, and what happened.
- Raw output that shows the problem, such as `hc get <terminal> --json`, `herdrex ls`, or the bridge log (`--daemon` writes it to `<user cache dir>/herdrex/herdrex-PORT.log`, e.g. `~/Library/Caches/herdrex/` on macOS).

Raw backend output next to what Herdrex sends to Rex is often enough to find the cause. [#1](https://github.com/elonnzhang/Herdrex/issues/1) is a good example.

## Before you write code

A small, focused fix can go straight to a pull request. For a new feature, a new flag, or a change to how sessions, windows, or blocks map between a backend and Rex, open an issue first so the approach can be agreed before you write it.

## Make the change

1. Fork the repository and branch from `main`.
2. To fix a bug, first write a test that reproduces it and watch it fail, then fix it. Give tests concrete inputs and expected outputs, not values copied from what the code returns.
3. Keep the change to what the issue needs. Unrelated cleanups, reformatting, and refactors go in their own pull request.
4. Follow the existing code. Run `gofmt`, and match the style of the package you are changing.

### Tests

- `sh scripts/check.sh` must pass before every commit. It builds, vets, checks `gofmt`, runs `go test -race ./...`, and runs shellcheck. It takes about 20 seconds, and CI runs the same script.
- Run `scripts/e2e.sh` after changing a backend, the Rex plugin, or the Herdr, tmux, hc, or Rex protocol code. It runs the end-to-end tests against real `herdr`, `tmux`, `hc`, and `rex` binaries. Each test starts its own servers under `/tmp`, so your running servers and sessions are left alone.
- Don't change `internal/e2e`, `scripts/livetest`, or `internal/architecture_test.go` to make a change pass. If one fails, work out whether the test or the code is wrong, and say so in the pull request.
- A test that fails only sometimes is a bug. Wait for a condition, not a fixed sleep.

### Commits

- Keep a pull request to one to three commits, each of which builds and passes `scripts/check.sh`.
- Write the subject in the imperative, without a trailing period: `Forward hc foreground argv0 to Rex`, not `Fixed argv0`.
- Use the body to say why the change is needed and how you verified it.
- Reference the issue: `Fixes #N`.

## Open a pull request

Describe the change in three parts:

- **Changes**: what changed and why, per file or area.
- **Tests**: the tests you added and what each one checks.
- **Verification**: what you ran, such as `sh scripts/check.sh`, `scripts/e2e.sh`, or a live run with your Herdrex, Rex, and backend versions.

[#2](https://github.com/elonnzhang/Herdrex/pull/2) is a good example.

Pull requests are merged by rebase, so `main` stays linear. If `main` has moved, rebase your branch onto it rather than merging `main` in.

## Releases

Maintainers cut releases with `scripts/release.sh vX.Y.Z`, which also updates the Homebrew tap. Contributors don't need to bump `VERSION` or change the tap.
