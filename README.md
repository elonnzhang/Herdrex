# Herdrex

<img src="web/assets/herdrex.svg" width="64" height="64" alt="Herdrex logo">

Bridge of herdr/hc/tmux and Rex. [中文](README.zh-CN.md)

Herdrex serves a Herdr server, a herdr-core (`hc`) daemon or a tmux server as a Rex host. Rex.app and the `rex` CLI connect to it like any other host and see Herdr's workspaces as sessions, its tabs as windows and its panes as blocks; with tmux, its sessions, windows and panes. Typing, pasting, mouse and wheel input go to the pane, and the pane's screen streams back from the backend.

https://github.com/user-attachments/assets/cd593644-6c46-46bb-bd8b-d7b2c5e89e24

![Herdr workspaces shown in Rex.app](imgs/herdrex-in-rex.png)

## Requirements

- [Rex](https://www.superlogical.com/rex/docs): [Download](https://www.superlogical.com/rex/download), [Rex.app for macOS](https://blob.superlogical.com/download/rex-app/preview/latest.dmg). Linux has only the server: see [Linux installation](https://www.superlogical.com/rex/docs/linux/installation).
- [herdr](https://herdr.dev/)
- [hc: herdr-core](https://herdr.dev/core/)
- [tmux](https://github.com/tmux/tmux/wiki) 3.2 or newer, for `herdrex tmux`
- For `herdrex BACKEND --remote`: `ssh` on this machine, and the backend (Herdr, `hc`, or tmux 3.2 or newer) on the other one.
- macOS, Linux, or Windows. On Windows, native binaries (`amd64`/`arm64` `.zip` archives on GitHub Releases) support `--remote ssh://...` bridges and Rex plugin management; to serve a local Herdr, `hc`, or tmux on Windows, run inside [WSL](https://learn.microsoft.com/windows/wsl/).

## Install

```sh
# add the tap (github.com/elonnzhang/homebrew-tap), then install
brew tap elonnzhang/tap
brew install elonnzhang/tap/herdrex
# upgrade to the latest release
brew update && brew upgrade elonnzhang/tap/herdrex
# or
go install github.com/elonnzhang/herdrex/cmd/herdrex@latest
# or download the release binary (macOS/Linux via install.sh; Windows .zip on GitHub Releases)
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh
```

`install.sh` downloads the archive for your system from the latest [GitHub Release](https://github.com/elonnzhang/Herdrex/releases), checks it against `checksums.txt`, and installs `herdrex` beside the one already on your PATH, else in `/usr/local/bin` or `~/.local/bin`. It leaves a Homebrew install alone and tells you to run `brew upgrade` instead. Run it again to update. `checksums.txt` is not signed and comes from the same Release as the archive, so it catches a damaged download but not a replaced Release. `HERDREX_VERSION=v0.1.0` picks a release, `HERDREX_INSTALL_DIR` the directory. Pushing a `v*` tag builds the archives for all six platforms (macOS, Linux, and Windows on `amd64` and `arm64`) in GitHub Actions (`.github/workflows/release.yml`). `scripts/release.sh vX.Y.Z` tags and pushes the release, waits for the workflow, checks the archive, and bumps the Homebrew formula in `elonnzhang/homebrew-tap` (`scripts/bump-tap.sh`).

`herdrex update` (or `herdrex upgrade`) does the upgrade for you through the way you installed it: `brew update` and `brew upgrade` for a Homebrew install, `go install ...@latest` when the binary is in `$GOBIN` or `$GOPATH/bin`, and, for a binary `install.sh` installed, the `install.sh` of the latest release tag (never the one on `main`). For a binary anywhere else, such as one built from source, pick with `--channel brew|go|script`; `--dry-run` prints the commands without running them. After updating, running background (`--daemon`) bridges are automatically restarted on the new binary via `herdrex restart` (`--restart=false` skips restarting; foreground bridges and `--new`/`--start` bridges that own a backend server are left running). If you upgraded outside `herdrex update` (e.g., `brew upgrade`, `go install`, or a local build), run `herdrex restart` (or `herdrex restart PID`) to switch running daemons onto the new binary immediately.

## Usage

Every command has the same shape: `herdrex BACKEND [--remote ssh://[USER@]HOST[:PORT][/SOCKET]] [OPTIONS]`. The first argument picks the backend, `herdr`, `hc` or `tmux` (`herdrex` alone is `herdrex herdr`); with `--remote` it drives that backend on another machine and serves it here, without it the one on this machine.

| Command | What it does |
|---|---|
| `herdrex` | serves a Herdr running on this machine; the same as `herdrex herdr` |
| `herdrex hc` | serves a `herdr-core` (`hc`) daemon and its remote machines as Rex host(s) |
| `herdrex tmux` | serves a tmux server: the one you are in, or `-S`/`-L`; `herdrex tmux test` tries it on a throwaway tmux |
| `herdrex BACKEND --remote ssh://HOST` | reaches that backend on another machine, then serves it here; `herdrex --remote ssh://HOST` is `herdrex herdr --remote ssh://HOST` |
| `herdrex --listen unix:///PATH` | serves this machine's Herdr on a Unix socket, which rex on another machine reaches as `ssh://USER@HOST/PATH` |
| `herdrex test` | starts a throwaway Herdr and serves it, to try Rex without touching yours |

### Serve `herdr-core` (`hc`)

```sh
herdrex hc --add-host              # serve local + remote hc machines on 127.0.0.1:7389 (Rex host "hc")
herdrex hc --ts --add-host=hc      # also serve over Tailscale (one QR code reaches all machines)
herdrex hc --multi-host --add-host # serve local on 7389 and each non-temporary remote machine on its own persisted port
herdrex hc --connect               # connect via `hc connect` stdin/stdout
herdrex hc --hc-session dev --daemon # named hc session (defaults to $HC_SESSION, then "default")
herdrex hc --hc-socket /tmp/hc.sock --daemon # explicit Unix socket in the background
herdrex hc --new                   # start an isolated hc under /tmp, stop and remove it on Ctrl+C
herdrex hc test                    # start an isolated hc, serve it as "hc-in-Rex", undo on Ctrl+C
```

`herdrex hc` derives Rex's topology automatically from `hc` facts without maintaining manual layouts:
- **Machine** -> unified `@machine/<session>` namespace by default (or dedicated Rex Host per non-temporary machine with `--multi-host`, persisted in `$XDG_STATE_HOME/herdrex/hc-ports.json` or sibling Unix sockets).
- **Session** -> `rex.session` label, else read-only `herdr.space` label, else the root terminal's immutable launch `cwd` Git repo name (or directory basename).
- **Window** -> `rex.window` / `herdr.tab` label, else each root terminal (orphaned `--outlive-parent` terminals promote cleanly to their own window).
- **Block** -> flattened parent-child descendants arranged in a Master-Stack BSP layout with sticky ratios/floats persisted best-effort via `hc` `doc.set("herdrex")`. Rex splits spawn with `no_parent: true` and `no_notify: true` so closing one pane never cascades to siblings or injects `<hc>` notes into interactive shells.

### Serve a tmux server

```sh
herdrex tmux --add-host                        # the tmux you are in ($TMUX), else tmux's default server, on 127.0.0.1:7390
herdrex tmux --tmux-name work --add-host=work  # tmux -L work
herdrex tmux --tmux-socket /tmp/t.sock         # tmux -S /tmp/t.sock
herdrex tmux --new --add-host=x                # a tmux of its own under /tmp; Ctrl+C stops it and removes its files
herdrex tmux test                              # the same, as Rex host "tmux-in-Rex"; Ctrl+C undoes it all
```

tmux's sessions are Rex sessions, its windows are windows and its panes are blocks. herdrex attaches one control-mode client (`tmux -C`) to each session, runs its tmux commands through it and streams the panes' output from it, so tmux clients and Rex work on the same panes at once. Rex's floating layers have no tmux counterpart: each one is a pane in a window of its own, which a tmux client sees as a window.

When a tmux window is open both in Rex and in a tmux client, the tmux client gets its size while that client's terminal has the focus and was used in the last 5 minutes, no earlier than Rex; otherwise Rex does. So switching to Rex.app hands the window to Rex and switching back hands it back, without a key press. Focus needs tmux 3.3 or newer with `focus-events` on; a terminal that does not report it always counts as focused, and the window follows the side used last.

### Serve the Herdr on this machine

`herdrex test` starts a Herdr at `/tmp/herdr/herdr-for-rex.sock`, serves it on 127.0.0.1:7388 as Rex host `herdr-in-Rex`, and on Ctrl+C removes that host, stops the server and deletes its socket, config and state.

```sh
herdrex --add-host        # serve the default Herdr on 127.0.0.1:7388, and add it to your Rex hosts
rex -S herdr ls           # the rex CLI now lists Herdr's workspaces as sessions
```

`--add-host` runs `rex hosts add`, which writes to your Rex home and syncs to all your devices; `--add-host=NAME` picks another name, and an existing host of that name has its endpoint replaced. Rex.app does not read those hosts: add the host in Rex.app under Settings > Remote Host, with the name and address herdrex prints when it starts, or scan the QR code it prints for each address.

Without `--herdr-socket`, the bridge finds Herdr's socket as `herdr` does: `HERDR_SOCKET_PATH`, then `HERDR_SESSION`, then the default session (`~/.config/herdr/herdr.sock` when `XDG_CONFIG_HOME` is unset).

```sh
herdrex                                    # Herdr at the default socket, on 127.0.0.1:7388
herdrex --herdr-socket /tmp/x.sock --port 7392
herdrex --start --herdr-socket /tmp/x.sock # start a new Herdr server there, stop it on Ctrl+C
herdrex --new                              # start a new one under /tmp, stop and remove it on Ctrl+C
herdrex --daemon                           # in the background, until kill PID
```

Without `--start` the bridge serves the Herdr already running at the socket. With `--start` it starts a new Herdr server there, with its config and state beside the socket (`x.sock`: `x.d`), and stops it on exit; it refuses a socket where a server is running, or one that would share your own Herdr's config. `--new` does the same at a socket of its own, `/tmp/herdrex-XXXX/herdr.sock`, and removes the server's files on exit too.

Without `--port` or `--listen`, each backend has a port of its own: Herdr 7388, hc 7389, tmux 7390, and with `--remote` 17388, 17389 and 17390. When that port is taken, herdrex takes the first free one from 7395 through 7400 (17395 through 17400 with `--remote`). An explicit `--port` is used as given. On start, herdrex also logs where the backend runs and the command that opens it in its own client, such as `HERDR_SOCKET_PATH=… herdr`, `tmux -S … attach`, or `ssh -t HOST …` for a remote one.

herdrex runs in the foreground until Ctrl+C (and reports OSC 7501 program status with `app=herdrex` when stderr is a terminal: `working` while starting and listening, `idle` on Ctrl+C/SIGTERM, `error` on startup or disconnect errors, and `clear` on clean exit). `--daemon` runs it in the background instead, in a session of its own so that it outlives the terminal: it returns once the bridge serves, or prints why it failed, and logs to `<user cache dir>/herdrex/herdrex-PORT.log` (`--log FILE` picks another). `kill PID`, with the pid it prints, stops it as Ctrl+C would.

### Serve a Herdr on another machine

```sh
herdrex --remote ssh://HOST                  # HOST is an SSH config alias
herdrex --remote ssh://user@host:2222        # or any user, host and SSH port
herdrex --remote ssh://HOST --ssh-option ProxyJump=jump  # what your SSH config does not set
herdrex --remote ssh://HOST --lan            # also serve it on this machine's LAN address
herdrex --remote ssh://HOST/tmp/x.sock         # the Herdr at an existing remote socket
herdrex --remote ssh://HOST/tmp/x.sock --start # start a new one there; Ctrl+C stops it
herdrex --remote ssh://HOST --new              # start a new one under /tmp; Ctrl+C stops it
```

`--remote` takes the URL as `rex -S` does: `ssh://[USER@]HOST[:PORT][/SOCKET]`, with an IPv6 address in brackets. PORT is the SSH port. SOCKET, the URL's path, is the backend's socket on HOST, the same as `--herdr-socket`, `--tmux-socket` or `--hc-socket` there. Everything else about the connection comes from your SSH config; `--ssh-option KEY=VALUE`, which you can repeat, adds what it does not, as `ssh -o` would.

`herdrex --remote` reads the socket of the Herdr running on the remote host, carries both of Herdr's sockets to this machine, and serves them as a Rex host here, so the panes on that machine appear in Rex.app as if they were local. Unless you start one with `--start` or `--new`, the remote Herdr must already be running; a server started that way runs on the remote host with its config and state beside its socket (`x.sock`: `x.d`), refuses to touch your own Herdr, and is stopped, with its files removed, when you press Ctrl+C. Ctrl+C closes the bridge and the SSH connection.

It picks the best transport the SSH server allows:

1. Unix socket forwarding through the SSH control master (`ssh -L`).
2. One SSH session carrying every connection, with a small Perl relay on the remote host.
3. Herdr's own `remote-api-bridge` and `remote-client-bridge`, one SSH session per connection, as `herdr --remote` does.

When your SSH config sets a `ControlPath` for the host, herdrex shares that master connection and leaves it open on exit; otherwise it opens a private one and closes it on exit. With `--remote`, herdrex takes the same bridge flags as without it (`--port`, `--ts`, `--tailnet-allow-identified`, `--tailscaled-socket`, `--lan`, `--allow`, `--allow-for`, `--notify`, `--add-host`, `--daemon`); `--ip` and `--listen` do not go with it, since it serves on 127.0.0.1. Because the connection is the tunnel, `--ssh-option` refuses the options that would detach it, idle it or give it a command: `ForkAfterAuthentication`, `SessionType`, `StdinNull`, `RemoteCommand` and `RequestTTY`.

Files pasted into a pane (Rex's file upload) are written to the remote host's temporary directory over the same SSH connection, so the path typed into the pane exists where that pane's programs run.

### Serve `hc` or tmux on another machine

```sh
herdrex tmux --remote ssh://HOST                  # the remote host's default tmux server
herdrex tmux --remote ssh://HOST --tmux-name work # tmux -L work there
herdrex tmux --remote ssh://HOST/tmp/tmux.sock    # tmux -S /tmp/tmux.sock there
herdrex tmux --remote ssh://HOST --new            # a throwaway tmux there; Ctrl+C stops it
herdrex hc --remote ssh://HOST                    # herdr-core there, through hc connect
herdrex hc --remote ssh://HOST --hc-session dev
```

They take the same SSH and bridge options as `herdrex --remote`. `herdrex tmux --remote` runs every tmux command, and the control-mode client of each attached session, over one shared SSH connection; `herdrex hc --remote` runs `hc connect` there. Uploads and downloads go to the remote host's files. `herdrex hc --remote` does not take `--new`, `--connect` or `--multi-host`. A new terminal whose directory does not exist over there, such as one a Rex client on another machine sends, starts in `hc`'s default directory instead.

### Or run herdrex on the other machine

```sh
# on the other machine, beside its Herdr
herdrex --listen unix:///home/you/.cache/herdrex/rex.sock --daemon
# here
rex hosts add box ssh://you@box/home/you/.cache/herdrex/rex.sock
rex -S box ls
```

`--listen unix:///PATH` serves on that Unix socket alone, with mode 0600, so that only your user on that machine can connect; `--ip`, `--port`, `--ts`, `--lan`, `--allow`, `--allow-for`, `--tailnet-allow-identified` and `--tailscaled-socket` do not go with it. For an `ssh://USER@HOST/PATH` host, rex and Rex.app forward the socket at PATH with `ssh -L` and run nothing on that machine, so herdrex must already be serving there (`--daemon` keeps it running after you log out). Every device that can `ssh` to the machine can use the host, and nothing runs on this one.

The SSH server must allow Unix socket forwarding (OpenSSH does by default). Through a relay that refuses it, as some company jump hosts do, rex reports "no Rex server is running at PATH"; use `herdrex --remote`, which falls back to one SSH session.

## Who may connect

The bridge keeps no accounts or passwords of its own, so by default it listens on loopback only, where only this machine can reach it.

- `--listen unix:///PATH` serves on a Unix socket instead, with mode 0600: only your user and root can connect, on this machine or through `ssh -L`.
- `--ts` also serves this machine's Tailscale IPv4 addresses (100.64.0.0/10), and the log shows each by its MagicDNS name. Tailscale callers are identified through host `tailscaled`'s LocalAPI (`/localapi/v0/status` and `whois`, discovering the usual Unix sockets and, on macOS, Tailscale.app's `ipnport` LocalAPI, or using `--tailscaled-socket /PATH`): by default only this machine's own Tailscale user may connect (`admission: "tailscale_owner"` in `server.status`). A machine can run more than one tailscaled, for example Homebrew's and Tailscale.app's, each in its own tailnet: a caller is identified by the instance that owns the local Tailscale address it reached, compared against that instance's own user. `--tailnet-allow-identified` admits any caller Tailscale can identify (`admission: "tailscale_identified"`); a tagged host has no owner, and a host whose tailscaled is not signed in has no Tailscale user, so owner-only mode refuses to start and needs that flag. Admitted callers get a `tailscale` principal in `server.whoami`. Only when no tailscaled socket is found (tailscaled is not installed, or keeps its socket where discovery does not look) and neither tailnet flag was given does herdrex log a warning and fall back to admitting any tailnet device; a socket that is found but cannot answer fails startup instead. `--tailscaled-socket` and `--tailnet-allow-identified` need a Tailscale address, so they come with `--ts`. This holds only on the Tailscale address: 100.64.0.0/10 is also the CGNAT range of carriers and cloud VPCs, so a caller from that range on a LAN address needs `--allow` like any LAN caller. `--ts` picks addresses by range, so a non-Tailscale interface with a 100.64.0.0/10 address is served too; that is a known limit.
- `--lan` also serves LAN addresses: bare `--lan` takes the LAN address on `en0`, and `192`, `172`, `10`, `ipv6`, an IP or a CIDR select others. Repeat `--lan` for several. If `en0` has no LAN address, name one explicitly, as `--lan 192` or `--lan 192.168.1.5`.
- A LAN address is served, but no LAN device may connect until `--allow` names the networks or addresses that may, as CIDR or bare addresses, comma-separated or repeated. Every other LAN caller gets 403. `--allow all` admits every address. `--allow-for 2h` limits `--allow` to that long after start (`30m`, `2h`); after that LAN callers get 403 and the LAN connections it admitted are closed, while loopback and Tailscale callers are not affected. It needs `--allow`. So `--lan` alone opens nothing.

A browser handshake (one with `Origin`) must name the bridge by IP address or `localhost` in `Host`, or it gets 403, so a web page whose name rebinds to this machine cannot connect. `rex` and Rex.app send no `Origin`, and Unix socket callers are not checked.

In a foreground terminal, herdrex prints each address it serves with its QR code, loopback included, as many side by side as the terminal is wide.

```sh
# this machine only
herdrex --add-host

# tailnet devices, only this machine's Tailscale user unless --tailnet-allow-identified is added
herdrex --ts --add-host=studio

# tailnet devices and one LAN subnet, on port 1234
herdrex --ts --lan --port 1234 --allow 192.168.1.0/24 --add-host

# this machine's addresses in the 192.* and 10.* ranges, for this machine only
herdrex --lan 192 --lan 10 --port 1234
```

## Rex plugin

```sh
# install the release binary and register the Rex plugin in one line
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh && PATH="$HOME/.local/bin:$PATH" herdrex rex install

# or, once herdrex is installed:
herdrex rex install                  # add the herdrex actions to Rex's command palette
herdrex rex install --key alt+cmd+h  # and bind Running Bridges to a key
herdrex rex uninstall
```

`herdrex rex install` writes the plugin (`plugin/init.lua`) to `plugins/herdrex/init.lua` beside the `init.lua` the Rex server reads, adds a block between `-- >>> herdrex >>>` and `-- <<< herdrex <<<` to that `init.lua` to load it, and runs `rex config reload`. Running it again replaces both; `uninstall` removes both. The command palette then has, in the `herdrex` category (searchable via `hix`, `hx`, `hrx`, or `herdrex`):

| Action | What it does |
|---|---|
| hix: Serve Herdr in Rex… | Starts a bridge for this host's Herdr or a new one (`herdrex --daemon`, on the backend's default port or a free fallback), for `herdr-core` (`herdrex hc --daemon` or `--new`), or for a Herdr over SSH (`herdrex --remote ssh://HOST` in the background, logging to `~/Library/Logs/herdrex/`), then offers Rex.app's Add Remote Host dialog with the address |
| hix: Running Bridges | Lists the bridges on this Mac; for one, opens its Herdr or `hc` TUI, runs `hc` terminal actions (`hc ls`, `hc ls --all`, `hc rm`, `hc prune`), adds it as a host, or stops it |
| hix: Stop a Bridge… | Stops one or all of them; a Herdr or `hc` a bridge started goes with it |
| hix: Open Herdr TUI in a Floating Pane | Runs Herdr's or `hc`'s TUI, or `tmux attach` for a `herdrex tmux` bridge on this Mac (the `tmux` binary is `opts.tmux`), in a floating pane attached to the bridge's server, or to this Mac's Herdr when no bridge runs. Over SSH it works only for a Herdr bridge, through the forwarded socket; `hc` and `tmux` bridges over SSH are refused |
| hix: hc ls | Lists live terminals on a running `herdrex hc` bridge |
| hix: hc ls --all | Lists live and finished terminals on a running `herdrex hc` bridge |
| hix: hc rm… | Removes a finished terminal on a running `herdrex hc` bridge |
| hix: hc prune | Removes all finished terminals on a running `herdrex hc` bridge |

If you load `plugins/herdrex/init.lua` directly with `require("plugins.herdrex").setup(opts)`, `setup()` works with no arguments. Optional fields: `bin` (default `"herdrex"`), `herdr` (default `"herdr"`), `hc` (default `"hc"`), `prefix` (default `"hix"`), `path` (default `PATH` prepending `~/.local/bin`, `~/go/bin`, `~/.cargo/bin`, `/opt/homebrew/bin`, `/usr/local/bin`, and Rex.app's server helper dir), and `key` (unbound by default; binds `herdrex_list` when set).

Rex.app runs the actions on this Mac whatever session is focused, so they start and list this Mac's bridges. The floating TUI opens only in a session on this Mac: in a session on another host the pane runs there, and in a herdrex host's session it is a Herdr pane, inside which Herdr refuses to run.

The actions use CLI helpers that work on their own too: `herdrex ls [--json]` lists the bridges running on this machine, including whether each runs as a background daemon or in the foreground (`"daemon": true|false` in JSON, `MODE` in table output; each records itself under `$XDG_STATE_HOME/herdrex/bridges`), `herdrex restart [PID... | --all]` restarts background `--daemon` bridges on the current binary, `herdrex stop PID... | --all` stops them as Ctrl+C would, and `herdrex rex hc ls [--all] | focus TERMINAL | rm TERMINAL... | prune` inspects, focuses, or cleans up terminals on a running `herdrex hc` bridge (exiting with an error if no `herdrex hc` bridge is running).

## Rex environment in new terminals

Terminals created through a bridge (except viewers) get `REX_SERVER`, `REX_SESSION`, and `REX_BLOCK`, so `rex` commands run in them reach the bridge without `-S`. Values set explicitly in `env` win; `TERM_PROGRAM` is left to the backend. A block's ID is pre-allocated, a session created through the bridge gets a pre-allocated ID too, and both match the IDs Rex returns and are persisted in the backend (Herdr metadata tokens, hc terminal labels, tmux user options), so they survive a bridge restart.

## Notifications

When an agent in a pane is blocked or done, the bridge sends Rex.app a `desktop_notification`, which Rex.app shows as a system notification. `--notify=false` turns this off.

## Limits

- **Herdr (`herdrex`, `herdrex --remote`)**: Herdr has no floating layers, so herdrex keeps them in memory (after a restart floating panes return to tiled). New panes support `cwd`, `env`, `path_prepend`, `theme`, and `initial_input`, while custom `command` / `shell` options are ignored. Herdr has no detached blocks or Lua scripts, so the Rex methods for them fail.
- **`herdr-core` (`herdrex hc`)**: Layout ratios, focus, zoom, and floating layers are kept in an overlay and persisted best-effort to `hc`'s core document (`doc.set("herdrex")`). Commands, env, cwd, themes, initial input, and real process exit codes are supported on new terminals; remote file uploads use `terminal.put` (up to 8 MiB raw). `hc` likewise has no detached blocks, undo-close, Lua scripts, or `split:` anchors.
- **tmux (`herdrex tmux`)**: Floating layers are windows of their own in tmux, so they outlive a restart and show in tmux clients. New panes take a command, env and cwd. tmux has no detached blocks or `split:` anchors, and a block cannot live outside a window.

## Development

Run `sh scripts/check.sh` for the build, vet, and offline tests. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to report bugs and send pull requests.

## Docs

The docs are in Chinese.

- [Usage guide](docs/USAGE.md) covers local and remote setups, listeners, and troubleshooting.
- [Capability matrix](docs/capacity.md) compares the 102 Rex 1.0.1 APIs and the 1.1 additions, spawn options, events, and trade-offs across Rex, Herdr, hc, and tmux.
- [Herdr method reference](docs/ref/herdr-methods.md) and [Rex method reference](docs/ref/rex-methods.md) list API fields.
- [Architecture](docs/ARCHITECTURE.md) explains the backend layer: one Go method per Rex call, the shared Common, and the Herdr, hc and tmux backends.
- [Rex documentation in Chinese](https://rex-docs-zh.vercel.app/) is the Chinese translation of Rex's own docs.

## License

[MIT](LICENSE)
