# Herdrex Rex Plugin

Start, inspect, and stop local or SSH `herdr` and `herdr-core` (`hc`) bridges, and open their TUIs (or `tmux attach` for a local `herdrex tmux` bridge) in a floating pane from Rex's command palette or `rex do`. [中文](README.zh-CN.md)

## Install

Requires the [`herdrex`](../README.md) binary on the machine running your Rex server.

### Recommended (CLI installer)

```sh
# Install herdrex and register the plugin in one line
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh && PATH="$HOME/.local/bin:$PATH" herdrex rex install
```

Or, once `herdrex` is installed:

```sh
herdrex rex install                  # writes plugins/herdrex/init.lua, updates init.lua, and reloads Rex
herdrex rex install --key alt+cmd+h  # also binds "Running Bridges" to a shortcut
herdrex rex uninstall                # removes the plugin file and init.lua block
```

### Manual (`init.lua`)

Copy this directory to `~/.config/rex/plugins/herdrex`, load it from `~/.config/rex/init.lua`, and reload:

```lua
require("plugins.herdrex").setup()
```

```sh
rex config reload
```

## Capabilities

The plugin registers eight custom actions under the `herdrex` command palette category with the short `hix:` (*Herdr in Rex*) title prefix (searchable via `hix`, `hx`, `hrx`, or `herdrex`). Every action supports interactive pickers/inputs in Rex.app and structured arguments + JSON output via `rex do`.

| Action (`name`) | Palette title | What it does |
| --- | --- | --- |
| `herdrex_start` | `hix: Serve Herdr in Rex…` | Starts a local or SSH bridge for Herdr or `herdr-core` (`hc`), reusing an existing matching bridge when possible, then offers Rex.app's **Add Remote Host** dialog. |
| `herdrex_list` | `hix: Running Bridges` | Lists all bridges running on this host with quick actions to open their TUI, run `hc` terminal actions (`hc ls` / `hc ls --all` / `hc rm` / `hc prune`), add as a remote host, stop a bridge, or start a new one. |
| `herdrex_stop` | `hix: Stop a Bridge…` | Stops a selected bridge or all running bridges; any temporary Herdr or `hc` server started by a bridge stops and cleans up with it. |
| `herdrex_herdr_tui` | `hix: Open Herdr TUI in a Floating Pane` | Opens `herdr` or `hc` TUI, or `tmux attach` for a local tmux bridge, in a centered floating layer attached to a bridge's socket/session (or this host's default Herdr), reusing an existing floating pane for the same target. Over SSH only Herdr bridges qualify. |
| `herdrex_hc_ls` | `hix: hc ls` | Lists live terminals on a running `herdrex hc` bridge (pass `all=true` to include finished terminals). |
| `herdrex_hc_ls_all` | `hix: hc ls --all` | Lists live and finished terminals on a running `herdrex hc` bridge, with quick actions to remove finished terminals or prune them all. |
| `herdrex_hc_rm` | `hix: hc rm…` | Removes a selected finished terminal (or all finished terminals) on a running `herdrex hc` bridge. |
| `herdrex_hc_prune` | `hix: hc prune` | Removes all finished/exited terminals on a running `herdrex hc` bridge. |

### `herdrex_start` — Serve Herdr or `hc` in Rex

- **Supported sources (`source`)**:
  - `default`: Serves this host's default Herdr socket (`HERDR_SOCKET_PATH`, `HERDR_SESSION`, or `~/.config/herdr/herdr.sock`). Reuses an already-running bridge for that socket instead of spawning duplicates.
  - `new`: Starts an isolated temporary Herdr under `/tmp` (`herdrex --daemon --new`) that is removed when stopped.
  - `hc`: Serves this host's default `herdr-core` (`hc`) daemon and its connected remote machines (`herdrex hc --daemon`). Reuses an already-running bridge for that `hc` socket.
  - `hc-new`: Starts an isolated temporary `hc` daemon under `/tmp` (`herdrex hc --daemon --new`).
  - `ssh`: Starts `herdrex --remote ssh://HOST` detached in the background, waits up to 20 seconds for it to register, and reuses an existing bridge for the same `HOST`.
- **Port selection**: Local daemons use the backend's default port (Herdr 7388, hc 7389, tmux 7390), or the first free one from `7395` through `7400`.
- **Add host prompt**: When triggered from the command palette or a key binding, offers to open Rex.app's Add Remote Host dialog (`client.host.add`) with the bridge's URL.
- **CLI usage**:
  ```sh
  rex do herdrex_start source=default --json
  rex do herdrex_start source=new --json
  rex do herdrex_start source=hc --json
  rex do herdrex_start source=hc-new --json
  rex do herdrex_start source=ssh host=user@host --json
  ```
  Returns `{ "pid": 1234, "url": "http://127.0.0.1:7388" }`.

### `herdrex_list` — Inspect & Manage Running Bridges

- Queries `herdrex ls --json` and displays each bridge's address, target (socket path, `hc`, temporary marker, or SSH host), and PID.
- Selecting a bridge opens an action menu to:
  - Open its Herdr or `hc` TUI in a floating pane (`herdrex_herdr_tui`),
  - For `hc` bridges, run quick terminal actions (`hc ls`, `hc ls --all`, `hc rm…`, `hc prune`),
  - Open Rex.app's Add Remote Host dialog (`client.host.add`), or
  - Stop that bridge (`herdrex_stop`).
- When no bridge is running, offers a direct shortcut to **Serve Herdr in Rex…** (`herdrex_start`).

### `herdrex_stop` — Stop Bridges

- Prompts to pick one running bridge or **All of them** (when multiple bridges run), then executes `herdrex stop --wait 10s`.
- Any temporary Herdr or `hc` instance started by the bridge terminates and removes its temporary files together with the bridge.
- **CLI usage**:
  ```sh
  rex do herdrex_stop pid=1234 --json
  rex do herdrex_stop all=true --json
  ```
  Returns `{ "stopped": "..." }`.

### `herdrex_herdr_tui` — Floating Herdr / `hc` / tmux TUI

- Opens `herdr`, `hc`, or `tmux -u ... attach` (for a local `herdrex tmux` bridge, with the `opts.tmux` binary and `TMUX`/`TMUX_PANE` cleared) inside a centered floating layer (`bounds = { 0.06, 0.06, 0.88, 0.88 }`) that closes cleanly when the TUI exits (`exit = { on_completion = true }`).
- **Target attachment**:
  - When multiple bridges run and no `pid` is given, prompts to pick one; when a single bridge runs, selects it automatically; when no bridge runs, attaches to this host's default Herdr.
  - Works with SSH-forwarded Herdr sockets (`herdrex --remote`; an `hc` or `tmux` bridge over SSH has no local socket, so it is refused), local `hc` sockets, `connect:` sessions, and isolated `/tmp/herdrex-hc-*` state/config directories.
  - Clears `HERDR_ENV`, `HC_TERMINAL_ID`, and `HC_TERMINAL_SOCKET` in the spawned pane so nested TUI guards do not block launch.
- **Pane reuse**: Labels each floating pane by target (`Herdr TUI (...)` or `hc TUI (...)`). Running the action again for the same bridge focuses its window and restores the existing floating layer (`"reused": true`) instead of stacking duplicates.
- **CLI usage**:
  ```sh
  rex do herdrex_herdr_tui --json
  rex do herdrex_herdr_tui pid=1234 --json
  ```
  Returns `{ "layer_id": "...", "herdr_socket": "...", "reused": true }` (`reused` is included when an existing floating layer is restored).

### `herdrex_hc_ls` / `herdrex_hc_ls_all` / `herdrex_hc_rm` / `herdrex_hc_prune` — Quick `hc` Terminal Actions

- Backed by `herdrex rex hc ls [--all]`, `herdrex rex hc focus <terminal>`, `herdrex rex hc rm <terminal>...`, and `herdrex rex hc prune`.
- Require a running `herdrex hc` bridge on this host; if none is running, they fail and prompt you to start `herdrex hc` first. When multiple `hc` bridges run and no `pid` is given, they prompt you to pick one.
- In Rex.app's command palette (or from **Running Bridges** on an `hc` bridge), `herdrex_hc_ls` and `herdrex_hc_ls_all` show the terminal list in a picker: pressing Enter on a live terminal focuses its pane and jumps straight to its session and tab in Rex.app; finished terminals can be removed individually or pruned all at once.
- **CLI usage**:
  ```sh
  rex do herdrex_hc_ls --json
  rex do herdrex_hc_ls all=true --json
  rex do herdrex_hc_ls_all --json
  rex do herdrex_hc_rm terminal=t7 --json
  rex do herdrex_hc_prune --json
  ```
  The underlying CLI helpers also work standalone:
  ```sh
  herdrex rex hc ls [--all] [--label K=V] [--pid PID] [--json]
  herdrex rex hc focus [--client-label LABEL] [--pid PID] [--json] -- TERMINAL
  herdrex rex hc rm [--pid PID] [--json] -- TERMINAL...
  herdrex rex hc prune [--pid PID] [--json]
  ```

## Options

`setup(opts)` works with no arguments and binds no keys unless `key` is specified:

```lua
require("plugins.herdrex").setup({
  bin = "herdrex",
  herdr = "herdr",
  hc = "hc",
  prefix = "hix",
  path = nil,
  key = nil,
})
```

| Option | Default | Description |
| --- | --- | --- |
| `bin` | `"herdrex"` | Path or command name of the `herdrex` binary. (`herdrex rex install` writes the resolved binary path.) |
| `herdr` | `"herdr"` | Path or command name of the `herdr` binary used by the floating TUI action. |
| `hc` | `"hc"` | Path or command name of the `hc` (`herdr-core`) binary used by the floating TUI action for local `hc` bridges. |
| `tmux` | `"tmux"` | Path or command name of the `tmux` binary used by the floating TUI action for local `tmux` bridges. |
| `prefix` | `"hix"` | Title prefix for command palette actions (can also be set via `herdrex rex install --prefix PREFIX`; `""` or `false` omits the prefix). All actions remain searchable via `hix`, `hx`, `hrx`, and `herdrex`. |
| `path` | `~/.local/bin`, `~/go/bin`, `~/.cargo/bin`, `/opt/homebrew/bin`, `/usr/local/bin`, Rex.app helper dir, + `PATH` | `PATH` passed when invoking `herdrex` and resolving `herdr` / `hc`. |
| `key` | `nil` (none) | Optional shortcut bound to `herdrex_list` (for example `"alt+cmd+h"`). |

## Clients and Limits

- Works with **Rex 1.0.1** and the **1.1.0 previews** (through preview.4) on **macOS** (`Rex.app` and `rex` CLI) and **Linux** (`rex` CLI / server).
- Actions execute on the machine whose Rex server loaded `init.lua`, so starting, listing, and stopping bridges act on that machine regardless of which remote session is focused.
- `herdrex_herdr_tui` must be run from a local session owned by that same Rex server (`ctx.server == nil`). Running it inside a remote host session or a `herdrex`-served session is rejected because the pane would run on the remote host or inside Herdr where nesting is disallowed.

## What It Runs, Reads, and Writes

- **Commands executed**:
  - `herdrex ls --json`
  - `herdrex --daemon [--new]` (picks default port 7388, or the first free port in 7395..7400)
  - `herdrex hc --daemon [--new]` (picks default port 7389, or the first free port in 7395..7400)
  - `herdrex --remote ssh://HOST` (detached via `sh -c`)
  - `herdrex stop --wait 10s [PID | --all]`
  - `herdrex rex hc --pid PID ls --json [--all]`
  - `herdrex rex hc --pid PID focus --json [--client-label LABEL] -- TERMINAL`
  - `herdrex rex hc --pid PID rm --json -- TERMINAL`
  - `herdrex rex hc --pid PID prune --json`
  - `sh -c 'command -v "$1"'` to resolve `herdr` / `hc` / `tmux`, then launches `herdr`, `hc`, or `tmux attach` inside a Rex floating pane
- **Environment & files read**:
  - `HOME`, `PATH`, `TMPDIR`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `XDG_RUNTIME_DIR`, `HERDR_SOCKET_PATH`, `HERDR_SESSION`, `HC_SOCKET`, `HC_SESSION`
  - Bridge state files managed by `herdrex` under `$XDG_STATE_HOME/herdrex/bridges`
- **Files written**:
  - Detached SSH bridge logs at `~/Library/Logs/herdrex/ssh-<host>.log`

## License

[MIT](../LICENSE)
