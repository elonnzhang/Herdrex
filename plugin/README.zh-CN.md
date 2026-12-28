# Herdrex Rex 插件

在 Rex 命令面板或 `rex do` 中启动、查看与停止本地或 SSH 的 `herdr` / `herdr-core`（`hc`）桥接，并在浮动 pane 中打开对应的 TUI（本机 `herdrex tmux` 桥接则是 `tmux attach`）。[English](README.md)

## 安装

需要运行 Rex Server 的机器上已安装 [`herdrex`](../README.zh-CN.md) 二进制文件。

### 推荐方式（CLI 自动安装）

```sh
# 一行安装 herdrex 发布二进制并注册 Rex 插件
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh && PATH="$HOME/.local/bin:$PATH" herdrex rex install
```

如果已经安装好 `herdrex`：

```sh
herdrex rex install                  # 写出 plugins/herdrex/init.lua、更新 init.lua 并重载 Rex 配置
herdrex rex install --key alt+cmd+h  # 同时为“Running Bridges”绑定快捷键
herdrex rex uninstall                # 移除插件文件与 init.lua 中的加载块
```

### 手动安装（`init.lua`）

将本目录放到 `~/.config/rex/plugins/herdrex`，在 `~/.config/rex/init.lua` 中加载并重载配置：

```lua
require("plugins.herdrex").setup()
```

```sh
rex config reload
```

## 提供的能力

插件会在 Rex 命令面板的 `herdrex` 分类下注册 8 个自定义动作，默认使用简短的 `hix:`（*Herdr in Rex*）标题前缀（命令面板支持输入 `hix`、`hx`、`hrx` 或 `herdrex` 快捷搜索）。所有动作既支持在 Rex.app 命令面板中通过交互式列表/输入框操作，也支持通过 `rex do` 传参调用并返回 JSON。

| 动作名（`name`） | 命令面板标题 | 作用 |
| --- | --- | --- |
| `herdrex_start` | `hix: Serve Herdr in Rex…` | 为本机或 SSH 上的 Herdr / `herdr-core`（`hc`）启动桥接，自动复用已存在的匹配桥接，随后提示打开 Rex.app 的 **Add Remote Host** 对话框。 |
| `herdrex_list` | `hix: Running Bridges` | 列出本机正在运行的所有桥接，可直接打开对应 TUI、调用 `hc` 终端快捷操作（`hc ls` / `hc ls --all` / `hc rm` / `hc prune`）、添加为远端 Host、停止桥接或启动新的桥接。 |
| `herdrex_stop` | `hix: Stop a Bridge…` | 停止指定的单个桥接或全部桥接；由桥接临时启动的 Herdr / `hc` 会一并停止并清理。 |
| `herdrex_herdr_tui` | `hix: Open Herdr TUI in a Floating Pane` | 在居中浮动层中打开对应桥接（或本机默认 Herdr）的 `herdr` / `hc` TUI，本机 tmux 桥接则运行 `tmux attach`，并自动复用同一目标已打开的浮动 pane。经 SSH 的桥接只支持 Herdr。 |
| `herdrex_hc_ls` | `hix: hc ls` | 列出运行中 `herdrex hc` 桥接上的活跃终端（传入 `all=true` 可包含已退出终端）。 |
| `herdrex_hc_ls_all` | `hix: hc ls --all` | 列出运行中 `herdrex hc` 桥接上的全部终端（含已退出），并可直接删除单个或全部已退出终端。 |
| `herdrex_hc_rm` | `hix: hc rm…` | 删除运行中 `herdrex hc` 桥接上指定的已退出终端（或一键清理全部已退出终端）。 |
| `herdrex_hc_prune` | `hix: hc prune` | 一次性删除运行中 `herdrex hc` 桥接上所有已退出（finished）终端。 |

### `herdrex_start` — 启动 Herdr / `hc` 桥接

- **支持的来源（`source`）**：
  - `default`：服务本机默认的 Herdr socket（按 `HERDR_SOCKET_PATH`、`HERDR_SESSION` 或 `~/.config/herdr/herdr.sock` 查找）；若该 socket 已有桥接在运行，则直接复用而不会重复启动。
  - `new`：在 `/tmp` 下启动一个临时隔离的 Herdr（`herdrex --daemon --new`），桥接停止时自动移除。
  - `hc`：服务本机默认的 `herdr-core`（`hc`）守护进程及其连接的远端机器（`herdrex hc --daemon`）；若该 `hc` socket 已有桥接则直接复用。
  - `hc-new`：在 `/tmp` 下启动一个临时隔离的 `hc` 守护进程（`herdrex hc --daemon --new`）。
  - `ssh`：以分离后台进程运行 `herdrex --remote ssh://HOST`，最多等待 20 秒直到桥接注册完成；同一 `HOST` 已有桥接时直接复用。
- **端口自动选择**：本机 daemon 桥接用后端的默认端口（Herdr 7388、hc 7389、tmux 7390），被占用时从 `7395` 到 `7400` 取第一个空闲的回环端口。
- **添加 Host 引导**：从命令面板或快捷键触发启动成功后，会弹窗询问是否打开 Rex.app 的 Add Remote Host 对话框（`client.host.add`）并展示桥接地址。
- **CLI 用法**：
  ```sh
  rex do herdrex_start source=default --json
  rex do herdrex_start source=new --json
  rex do herdrex_start source=hc --json
  rex do herdrex_start source=hc-new --json
  rex do herdrex_start source=ssh host=user@host --json
  ```
  返回 `{ "pid": 1234, "url": "http://127.0.0.1:7388" }`。

### `herdrex_list` — 查看与管理运行中的桥接

- 调用 `herdrex ls --json` 列出本机所有桥接的地址、目标来源（socket 路径、`hc`、临时实例或 SSH 主机）和 PID。
- 选中任意桥接后，可直接选择：
  - 在浮动 pane 中打开它的 Herdr 或 `hc` TUI（`herdrex_herdr_tui`）；
  - 对于 `hc` 桥接，运行终端快捷操作（`hc ls`、`hc ls --all`、`hc rm…`、`hc prune`）；
  - 打开 Rex.app 的 Add Remote Host 对话框（`client.host.add`）；
  - 停止该桥接（`herdrex_stop`）。
- 当前没有任何运行中的桥接时，会直接提供快捷入口调用 **Serve Herdr in Rex…**（`herdrex_start`）。

### `herdrex_stop` — 停止桥接

- 交互式选择要停止的单个桥接，存在多个桥接时额外提供 **All of them** 选项，底层执行 `herdrex stop --wait 10s`。
- 由桥接通过 `--new` 启动的临时 Herdr 或 `hc` 实例会随桥接一同终止并清理临时目录。
- **CLI 用法**：
  ```sh
  rex do herdrex_stop pid=1234 --json
  rex do herdrex_stop all=true --json
  ```
  返回 `{ "stopped": "..." }`。

### `herdrex_herdr_tui` — 浮动窗口打开 Herdr / `hc` / tmux TUI

- 本机 `herdrex tmux` 桥接运行 `tmux -u ... attach`（用 `opts.tmux` 指定的程序，并清除 `TMUX`、`TMUX_PANE`）；其余运行 `herdr` 或 `hc`。
- 在居中浮动层（`bounds = { 0.06, 0.06, 0.88, 0.88 }`）中运行 `herdr` 或 `hc` TUI，退出时自动关闭该 pane（`exit = { on_completion = true }`）。
- **目标附着**：
  - 未传 `pid` 时：多个桥接会弹窗选择，仅有一个桥接时自动选中，没有桥接时连接本机默认 Herdr。
  - 同时兼容 SSH 转发的 Herdr socket（`herdrex --remote`；经 SSH 的 `hc` 和 `tmux` 桥接没有本地 socket，会被拒绝）、本机 `hc` socket、`connect:` 会话模式以及 `/tmp/herdrex-hc-*` 隔离状态/配置目录。
  - 启动前自动清除 `HERDR_ENV`、`HC_TERMINAL_ID`、`HC_TERMINAL_SOCKET`，避免嵌套检测阻止 TUI 启动。
- **浮动 Pane 复用**：每个目标的浮动 pane 带有独立标签（`Herdr TUI (...)` 或 `hc TUI (...)`）。对同一桥接再次触发时，会自动切回对应窗口并恢复原有浮动层（返回 `"reused": true`），避免重复叠开。
- **CLI 用法**：
  ```sh
  rex do herdrex_herdr_tui --json
  rex do herdrex_herdr_tui pid=1234 --json
  ```
  返回 `{ "layer_id": "...", "herdr_socket": "...", "reused": true }`（仅在复用已有浮动层时包含 `reused`）。

### `herdrex_hc_ls` / `herdrex_hc_ls_all` / `herdrex_hc_rm` / `herdrex_hc_prune` — `hc` 终端快捷动作

- 底层调用 `herdrex rex hc ls [--all]`、`herdrex rex hc focus <terminal>`、`herdrex rex hc rm <terminal>...` 与 `herdrex rex hc prune`。
- 要求本机已有正在运行的 `herdrex hc` 桥接；若未启动会直接报错并提示先启动 `herdrex hc`。存在多个 `hc` 桥接且未指定 `pid` 时会弹窗选择。
- 在 Rex.app 命令面板（或 **Running Bridges** 选中 `hc` 桥接的菜单）中触发 `herdrex_hc_ls` / `herdrex_hc_ls_all` 时，会在交互列表中展示终端状态：选中活跃终端按回车会自动聚焦对应窗格并跳转到 Rex.app 中相应的 Session 和 Tab；已退出终端支持快捷展开、单个删除或 `hc prune` 批量清理。
- **CLI 用法**：
  ```sh
  rex do herdrex_hc_ls --json
  rex do herdrex_hc_ls all=true --json
  rex do herdrex_hc_ls_all --json
  rex do herdrex_hc_rm terminal=t7 --json
  rex do herdrex_hc_prune --json
  ```
  对应的 CLI 辅助子命令也可以直接运行：
  ```sh
  herdrex rex hc ls [--all] [--label K=V] [--pid PID] [--json]
  herdrex rex hc focus [--client-label LABEL] [--pid PID] [--json] -- TERMINAL
  herdrex rex hc rm [--pid PID] [--json] -- TERMINAL...
  herdrex rex hc prune [--pid PID] [--json]
  ```

## 配置项

`setup(opts)` 无参即可运行，除非显式传入 `key`，否则不会占用任何快捷键：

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

| 选项 | 默认值 | 说明 |
| --- | --- | --- |
| `bin` | `"herdrex"` | `herdrex` 可执行文件路径或命令名（`herdrex rex install` 会自动写入解析后的绝对路径）。 |
| `herdr` | `"herdr"` | 打开 Herdr 浮动 TUI 时使用的 `herdr` 命令或路径。 |
| `hc` | `"hc"` | 打开本机 `hc` 桥接浮动 TUI 时使用的 `hc`（`herdr-core`）命令或路径。 |
| `tmux` | `"tmux"` | 打开本机 `tmux` 桥接浮动窗格时使用的 `tmux` 命令或路径。 |
| `prefix` | `"hix"` | 命令面板动作的标题前缀（也可通过 `herdrex rex install --prefix PREFIX` 设置；传 `""` 或 `false` 则省略前缀）。所有动作同时支持用 `hix`、`hx`、`hrx`、`herdrex` 快捷搜索。 |
| `path` | 前置 `~/.local/bin`、`~/go/bin`、`~/.cargo/bin`、`/opt/homebrew/bin`、`/usr/local/bin`、Rex.app Server 目录 + `PATH` | 调用 `herdrex` 及查找 `herdr` / `hc` 时使用的 `PATH`。 |
| `key` | `nil`（不绑定） | 可选快捷键，传入后绑定到 `herdrex_list`（例如 `"alt+cmd+h"`）。 |

## 适用客户端与限制

- 适用于 **Rex 1.0.1** 与 **1.1.0 各 preview**（含 preview.4），已在 **macOS**（`Rex.app` 与 `rex` CLI）与 **Linux**（`rex` CLI / Server）环境验证。
- 所有动作均在加载 `init.lua` 的本地 Rex Server 所在机器上执行，无论当前焦点在哪个远端 Session，启动、列出与停止的都是本机桥接。
- `herdrex_herdr_tui` 只能在本地 Rex Server 所属的 Session 中调用（`ctx.server == nil`）。在远端 Host Session 或 `herdrex` 桥接出来的 Session 中调用会被拒绝，因为前者的 pane 运行在远端主机，后者本身就是 Herdr/`hc` pane，不支持嵌套启动。

## 本机执行的命令与读写路径

- **执行的命令**：
  - `herdrex ls --json`
  - `herdrex --daemon [--new]`（默认选 7388，冲突时顺延至 7395..7400 中首个空闲端口）
  - `herdrex hc --daemon [--new]`（默认选 7389，冲突时顺延至 7395..7400 中首个空闲端口）
  - `herdrex --remote ssh://HOST`（通过 `sh -c` 后台分离启动）
  - `herdrex stop --wait 10s [PID | --all]`
  - `herdrex rex hc --pid PID ls --json [--all]`
  - `herdrex rex hc --pid PID focus --json [--client-label LABEL] -- TERMINAL`
  - `herdrex rex hc --pid PID rm --json -- TERMINAL`
  - `herdrex rex hc --pid PID prune --json`
  - `sh -c 'command -v "$1"'` 解析 `herdr` / `hc` / `tmux` 路径，并在 Rex 浮动 pane 中启动 `herdr`、`hc` 或 `tmux attach`
- **读取的环境变量与文件**：
  - `HOME`、`PATH`、`TMPDIR`、`XDG_CONFIG_HOME`、`XDG_STATE_HOME`、`XDG_RUNTIME_DIR`、`HERDR_SOCKET_PATH`、`HERDR_SESSION`、`HC_SOCKET`、`HC_SESSION`
  - `$XDG_STATE_HOME/herdrex/bridges` 下的桥接记录（经由 `herdrex ls` 读取）
- **写入的文件**：
  - SSH 桥接后台日志：`~/Library/Logs/herdrex/ssh-<host>.log`

## 许可证

[MIT](../LICENSE)
