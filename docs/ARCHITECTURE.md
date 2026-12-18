# xRex 架构：backend 层

xRex 把一个终端复用器（`herdr`、herdr-core `hc`、`tmux`）当作 Rex host 提供给 Rex。本文说明这件事的核心：`internal/backend` 这一层怎样定义"一个 Rex server 提供什么"，以及具体后端怎样接进来。用法和部署见 [USAGE.md](USAGE.md)。

## 1. 分层

```
Rex.app / rex CLI
      │  rex.control.v1（WebSocket JSON）、rex.data.terminal.v1、rex.data.bytes.v1
      ▼
pkg/rex/server          连接、hello、事件 seq、attach、客户端在线状态、数据 ticket 和握手
      │  每个 Rex 调用 → 一个 server.Handler
      ▼
internal/backend        Backend 接口（每个 Rex 调用一个 Go 方法）、Methods 表、Register 分发、
      │                 Common（各后端共用的有状态逻辑）、Unsupported
      ▼
internal/backend/herdr  internal/backend/hc  internal/backend/tmux   具体后端：内嵌 Common，覆盖能做的方法
      │                    │                    │
      ▼                    ▼                    ▼
pkg/herdr/...           pkg/hc               pkg/tmux               各自协议的客户端，不知道 Rex
```

一句话：**backend 定义 Rex server 提供的能力，后端实现只回答"我的复用器怎么做到"。**

- `pkg/rex/server` 只做所有 Rex server 都一样的协议工作，不知道有哪些方法。
- `internal/backend` 知道 Rex 的全部方法（从 Rex 的 schema 生成），但不知道任何具体复用器。
- 后端包只知道自己的复用器，不处理 Rex 协议细节，也不重复实现各后端相同的逻辑。

## 2. 包和依赖规则

`internal/architecture_test.go` 的 `TestPackageBoundaries` 强制下面的规则：

| 包 | 职责 | 不得导入 |
|---|---|---|
| `pkg/rex`、`pkg/rex/server`、`pkg/rex/client`、`pkg/rex/termstream` | Rex 协议的类型、服务端、客户端、终端数据编码 | 任何复用器包、`internal`、`cmd` |
| `pkg/herdr/**`、`pkg/hc`、`pkg/tmux` | 各复用器的客户端 | `pkg/rex`、彼此、`internal`、`cmd` |
| `internal/backend`（只查本层） | 接口、分发、Common | 任何复用器包、`internal/model`、三个后端子包、`cmd` |
| `internal/backend/herdr` | Herdr 后端 | `pkg/hc`、`pkg/tmux`、另外两个后端、`cmd` |
| `internal/backend/hc` | hc 后端 | `pkg/herdr`、`pkg/tmux`、另外两个后端、`cmd` |
| `internal/backend/tmux` | tmux 后端 | `pkg/herdr`、`pkg/hc`、`internal/model`、另外两个后端、`cmd` |
| `cmd/herdrex` | 命令行、监听、注册表、Rex 插件 | — |

后端之间互不导入。需要共用的逻辑放进 `internal/backend`；需要共用的协议代码放进对应的 `pkg/`。

## 3. Backend 接口

`Backend` 是一个大接口，按类别内嵌小接口（`backend.go`、生成的 `api_gen.go`）：

```go
type Backend interface {
	Server; Platform; Session; Window; Block; Layer; Focus
	Ownership; Client; Hosts; Target; Terminal
	Data  // DataSource：data.connect 的数据流
	Hooks // ClientGone、ClientDetached
}
```

| 类别 | 方法数 | 内容 |
|---|---|---|
| Server | 4 | status、version、stop、config_reload |
| Platform | 12 | pairing、tailscale、apple 权限（Herdrex 一律不支持） |
| Session | 11 | list、view、attach、create、destroy、bootstrap、标签、排序 |
| Window | 8 | new_window、close、focus、移动、标签 |
| Block | 12 | new_split、new_block、close、swap、move、float、zoom、标签、描述 |
| Layer | 7 | new_layer、close、raise/lower、resize、state |
| Focus | 5 | focus_direction、上一个/下一个 pane、focus_history.reverse |
| Ownership | 2 | own_block、disown_block |
| Client | 8 | keymap、perform、reply、inspect、action、key、set_script、undo_close |
| Hosts | 3 | hosts.list / put / remove |
| Target | 2 | target.resolve / complete |
| Terminal | 21 | 终端 block 方法：write、resize、size、history、format、pwd、upload、download、list_dir、blob、clipboard 等 |

约定：

- **每个 Rex 调用对应一个 Go 方法**，参数和结果是从 schema 生成的类型（`types_gen.go`）：

  ```go
  SessionView(ctx context.Context, c *server.Client, p *SessionViewParams) (*SessionViewResult, error)
  ```

  没有参数的调用省掉 `p`；没有结果的调用只返回 `error`。返回 `*rex.Error` 时原样发给客户端。
- **终端 block 方法**多一个 `BlockTarget{SessionID, BlockID}` 参数，例如 `TerminalWrite(ctx, c, t, p)`。它们同时以 `block.method`（`method` 字段带或不带 `terminal.` 前缀）和顶层名字（如 `terminal.write`）两种形式可调。
- **有 7 个调用不经过 Backend**，由 `pkg/rex/server` 自己回答：`server.whoami`、`help.all`、`client.list`、`client.set_label`、`session.detach`，以及 `data.connect` 的 ticket 校验部分（之后交给 `DataSource`）。`block.method` 由 Register 分发给 Terminal 方法。

## 4. 分发：Methods 表和 Register

生成代码里有两张表：

- `Methods`（`api_gen.go`）：每个 Rex 调用一行，记录 Rex 名字、Go 方法名、所属接口、`Since`（加入它的 API revision，低于这个 revision 的连接收到 `revision_too_low`）、`Idempotent`（是否接受 `idempotency_key`）、`ServedBy`、`BlockMethod`。
- `handlers` 和 `blockMethods`（`dispatch_gen.go`）：每个调用一段"解码并调用"的代码——先检查必填字段（缺了返回 `bad_request: X is required`），再解码成参数类型，调用 Backend 方法，结果为 nil 时发 `{}`。

`backend.Register(srv, b)` 把一个后端挂到 server 上：

1. 如果 `b` 内嵌了 `Common`，把 `srv` 和 `b` 本身绑进去（`Common.Srv`、`Common.Self`）。
2. `srv.Data = b.DataSource`，`srv.OnDisconnect = b.ClientGone`，`srv.OnDetach = b.ClientDetached`。
3. 遍历 `Methods`，用 `HandleSince` / `HandleIdempotent` 注册每个调用；会移动焦点的调用（`focusMoving`，如 focus_*、new_split、close_window、block.close）外面包一层 `trackFocus`，在调用前后记录调用者的焦点位置，供 `focus_history.reverse` 使用。
4. 注册 `block.method` 和每个终端方法的顶层名字。
5. `srv.SetHelp` 装入内嵌的 `rex-help.json`，作为 `help.all` 和 `session.help` 的内容。

后端从不自己调用 `srv.Handle`。新增 Rex 调用时只需重新生成，编译器会指出哪些后端缺方法（嵌了 `Common` 的后端会自动得到 `not_supported` 的默认实现）。

## 5. Unsupported 和 Common

### 5.1 Unsupported

`Unsupported`（`unsupported_gen.go`）对每个方法都返回 `not_supported`，`DataSource` 也返回 `not_supported`，两个 hook 什么都不做。它让"不支持"成为默认值：后端只覆盖自己能做的方法。

### 5.2 Common

`Common` 内嵌 `Unsupported`，实现各后端都一样、而且**带状态**的逻辑。具体后端写成：

```go
type Backend struct {
	backend.Common
	// 复用器自己的状态
}

var _ backend.Backend = (*Backend)(nil)
```

Go 没有虚方法，`Common` 里调用 `c.SessionView(...)` 只会调到自己的默认实现。所以 Register 把完整的后端存进 `Common.Self`，`Common` 需要后端的数据时一律通过 `c.Self` 调用。

`Common` 负责的调用和状态：

| 功能 | 调用 | 保存的状态 |
|---|---|---|
| 客户端操作 | client.keymap / inspect / perform / reply / action | 每个客户端声明的 action、perform 队列（最多 16 个，默认超时 10 秒、最长 30 秒） |
| 焦点历史 | focus_history.reverse，以及 Register 的焦点记录 | 每个客户端在各会话中的焦点位置（存在 `pkg/rex/server` 里） |
| owner 和尺寸仲裁 | own_block（take / request）、disown_block、terminal.resize / size | block 的 owner、排队等待的客户端、每个客户端想要的尺寸 |
| 上传、下载、列目录 | terminal.upload_begin / download_begin / list_dir | 进行中的上传批次（单文件 256 MiB、每批 64 个、空闲 5 分钟过期） |
| blob 和剪贴板 | terminal.blob_read / clipboard_read | 每个 block 的 blob 和 OSC 52 剪贴板内容 |
| 杂项 | server.version、server.config_reload、session.help、block_creator.list、hosts.*、client.set_script、client.undo_close、terminal.ports、program_resume_records、平台类调用 | instance id、配置 generation |

客户端断开时 `Common.ClientGone` 清掉它的 perform、上传、owner 和尺寸记录；离开一个会话时 `ClientDetached` 交出它在该会话的 block。后端如果覆盖这两个 hook，必须在里面调用 `b.Common.ClientGone` / `b.Common.ClientDetached`。

### 5.3 后端要为 Common 提供的

`Common` 通过 `Self` 调用这些方法，后端必须实现得正确：

| 方法 | Common 用它做什么 |
|---|---|
| `SessionView` | 校验 block 属于会话；读 `active_window_id` 和各窗口的 `focused_block_id` 记录焦点。视图里的 `blocks[].owner` 用 `b.Owner(blockID)` 填 |
| `SessionFocusBlock` | focus_history.reverse 跳回去时调用；必须同时激活 block 所在窗口 |
| `TerminalPwd` | list_dir、上传、下载里相对路径的基准；没有就用 home |
| `TerminalWrite` | 上传完成后写入 `ESC[200~路径 路径ESC[201~`；后端要把它当作一次粘贴投递 |

可选接口，后端实现了 `Common` 才会用：

| 接口 | 作用 |
|---|---|
| `Sizer{BlockSize, ApplyBlockSize}` | Common 仲裁出尺寸后，用它读和应用 block 的实际尺寸；没实现时 terminal.resize 返回 `not_supported` |
| `OwnerWatcher{OwnersChanged}` | owner 变化后通知后端，让会话 revision 前进并发 `session_view_changed` |
| `FocusPlacer{FocusPlace}` | 记录焦点时代替 `SessionView`，读活动窗口和它的焦点 block；结果必须和视图一致。Herdr 从 snapshot 读，省掉每个窗口一次 `layout.export` |
| `FileSource{BlockFiles}` | block 的文件不在本机时（比如经 SSH 的远端 Herdr），返回那边的 `Files`；默认用本机的 `LocalFiles` |
| `UploadLimit{MaxUploadSize}` | `Files` 能存的单文件上限比 Common 的小时实现 |

后端在合适的时机调用 `Common` 的这些方法：

| 方法 | 什么时候调用 |
|---|---|
| `ClaimCreated(c, sid, blockIDs...)` | 新建的 block 出现在视图里之后。Common 把它们交给创建者，发 `block_owner_changed`（reason `create`），应用 owner 的尺寸 |
| `ForgetBlock(blockID)` | block 关闭后，清掉它的 blob、剪贴板、owner 和尺寸记录 |
| `Page(block, content, maxBytes)`、`PutBlob` | 给 format / history 结果分页，大段文本存成 blob |
| `ClipboardWritten(sid, block, b64)` | 解析出 OSC 52（`OSC52Parser`）后，保存内容并发 `clipboard_written` |
| `InstanceID()`、`ConfigGeneration()` | 填 server.status，保证和 client.keymap 报的一致 |
| `TerminalCreator(hostID)` | 需要 terminal creator 描述时 |

文本工具 `TrimTrailingSpaces`、`StripANSI`、`ANSIToHTML` 也在 `internal/backend`。

## 6. 三个后端

| | herdr | hc（herdr-core） | tmux |
|---|---|---|---|
| 包 | `internal/backend/herdr` | `internal/backend/hc` | `internal/backend/tmux` |
| 协议客户端 | `pkg/herdr/jsonapi`（JSON API）、`term`（直连终端协议）、`endpoint`、`cli` | `pkg/hc`（分帧 JSON-RPC） | `pkg/tmux`（命令行和 `tmux -C` control mode） |
| Rex 会话 | herdr workspace | 由终端的标签、启动目录推出；远端机器以 `@machine/<session>` 命名 | tmux session |
| Rex 窗口 | herdr tab | `rex.window` 标签，否则每个根终端一个 | tmux window |
| Rex block | herdr pane | hc 终端（子孙终端压平进根终端的窗口） | tmux pane |
| 浮动层 | Herdr 没有，后端自己维护：浮动的 pane 仍在 Herdr 的布局里，后端记录哪些 pane 属于哪一层 | 后端维护的覆盖层，尽量存进 hc 的 `doc.set("herdrex")` | 单独的 tmux window，用户选项记录它浮在哪个窗口上 |

三个后端的内部结构大致相同：

- **快照和 revision。** `Refresh` 读一次复用器的完整拓扑，算出每个会话视图的签名；签名变了，revision 前进，发 `session_view_changed`，有增删时发会话创建、销毁事件。`Watch` 订阅复用器的变化通知并触发 Refresh，`Poll` 定时 Refresh 兜底。后端自己发起的修改调用之后 `settle`：刷新一次，如果视图没变就主动把 revision 往前推，保证调用结果里的 revision 一定新于调用前。
- **ID。** Rex 的 id 和复用器原生 id 双向映射，按 host 区分。
- **数据流。** `DataSource` 为每个 block 返回一个服务函数：先发当前屏幕，再持续转发输出，并把客户端发来的输入写回复用器。同一个 block 的多个 Rex 数据流共用一条到复用器的连接（hub），由 hub 分发。连接的粒度取决于复用器：Herdr 每个 pane 一条直连终端连接；tmux 每个 session 一个 control client，因为 `%output` 只发给所属 session 的客户端。tmux pane 的尺寸也从这条连接取：`%layout-change` 和 `%output` 在同一个有序的流里，数据流照这个顺序发 resize，程序按新尺寸画的内容总是落进同样大小的终端。
- **tmux 命令。** 每起一个 `tmux` 进程要几十毫秒，走 SSH 更久。`WatchTopology` 运行期间，`CLIDriver` 的命令改由它的 control client 执行，结果从 `%begin`/`%end` 取。含换行的参数在 control mode 里放不进一行，仍起进程；命令没写进去连接就断了，也退回起进程。`kill-*` 关掉这个 client 自己的 session 时，tmux 先答完再让它退出，之后发出的命令得不到回答：只读的命令和 `kill-*` 这时再起进程跑一遍，`kill-*` 报找不到目标算已经关掉；其他命令不知道跑没跑过，照实报错。输入短的用 `send-keys -H` 一个键一个键地打，256 字节起改用 `set-buffer` 加 `paste-buffer -S -r` 粘贴：tmux 打 4 KiB 要约 30 ms，粘贴约 3 ms。粘贴和 tmux 自己的粘贴一样直接交给程序，pane 在 copy mode 里也一样；含 NUL 的输入放不进 tmux 字符串，仍然打键。
- **tmux 的窗口尺寸。** herdrex 的 control client 带 `ignore-size`，只要有原生客户端 attach 在同一个窗口上，tmux 就忽略它的尺寸。`internal/backend/tmux/clients.go` 因此自己决定尺寸：`watchClients` 每 250ms 用 `list-clients` 读原生客户端的终端有没有焦点（`client_flags` 里的 `focused`，需要 tmux 3.3 及以上、开着 `focus-events`）和它最近一次按键或获得焦点的时间（`client_activity`，精确到秒），Rex 的输入和新尺寸记为 Rex 的使用时间。原生客户端的终端有焦点、5 分钟内用过、而且用得不比 Rex 早时，窗口归原生客户端：恢复窗口原来的 `window-size`，交还给 tmux 自己的规则；否则用 `resize-window` 把窗口固定到 Rex 要的尺寸，先记下原来的 `window-size`。所以切到 Rex.app 时原生终端失去焦点，窗口很快换成 Rex 的尺寸，切回去又换回来，两边都不用按键。终端不报告焦点时，它的客户端一直算有焦点，规则退回到"最后使用的一端"。最后一个原生客户端离开后，窗口回到 Rex 的尺寸；后端退出时恢复所有被改过的 `window-size`。Rex 对同一窗口的每个 block 分别发 resize，逐个生效会让三个 pane 的窗口连缩三次、其中两次是没人要的尺寸，所以 `ApplyBlockSize` 只记下尺寸，等这个窗口 20ms 内不再有新请求（最多等 60ms）再按所有 block 的最新尺寸改一次；`terminal.size` 会先把待改的尺寸生效。`size_changed` 由刷新时看到的 pane 实际尺寸发出，所以和数据流里的尺寸始终一致。

## 7. 一次调用的完整路径

以 `session.new_split` 为例：

1. Rex 客户端发请求。`pkg/rex/server` 按连接顺序取出，检查 API revision，找到 Register 注册的 handler。
2. 这个调用会移动焦点，`trackFocus` 先通过 `Self.SessionView` 记下调用者当前的焦点。
3. `dispatch_gen.go` 里的代码检查必填字段，解码成 `SessionNewSplitParams`，调用 `b.SessionNewSplit`。
4. 后端让复用器分屏，`settle` 拿到新视图和 revision，调用 `b.ClaimCreated` 把新 block 交给调用者。
5. `trackFocus` 再记一次焦点；结果编码后发回。视图变化事件发给所有 attach 了这个会话的客户端。

数据流：客户端拿到 ticket 后连 `data.connect`，`pkg/rex/server` 校验 ticket、完成握手，然后调用 `b.DataSource`。终端数据用 `pkg/rex/termstream` 编码。上传和下载的字节流（`rex.data.bytes.v1`）由 `Common` 处理，不经过后端。

## 8. 跟随 Rex 的版本

`internal/backend` 对应 Rex 的一个具体版本，版本信息记录在 `api_gen.go`：

```go
RexVersion     = "1.0.1"
RexCommit      = "fd6318a2..."
APIRevision    = 31
APIMinRevision = 7
SchemaSHA256   = "..."
```

升级到新的 Rex：

1. `tools/apidoc/update-rex.sh REX_BIN`：用新的 rex 起一个使用独立 HOME 的临时 server，导出它的 API schema 到 `rex-help.json`，再运行 `tools/apidoc/gogen.py` 重新生成四个 `*_gen.go`。正在运行的 Rex 不受影响。
2. gogen.py 会列出新增和删除的方法。新方法要在 gogen.py 的 `CATEGORIES` 里归类；如果新方法要求更高的 revision，加进 `SINCE`。revision 升高时手动修改 `pkg/rex/rex.go` 的 `rex.APIRevision`。
3. 编译。签名变了的方法、缺失的方法，编译器会逐个指出到具体后端。
4. schema 里没有 `output_schema` 的调用会被生成成只返回 error。实际有结果的要登记进 gogen.py 的 `UNTYPED_RESULT`（目前只有 `session.help`），生成为 `json.RawMessage`。Rex 哪天给它补上了 schema，gogen.py 会报错，提示删掉这条登记。

生成的文件不要手改。

## 9. 新增一个后端

1. 在 `pkg/` 下写复用器的客户端，只依赖标准库。
2. 新建 `internal/backend/<name>`：`type Backend struct{ backend.Common; ... }`，构造时设置 `b.Version`（server.version 报的 rex_version）和 `b.HostID`。
3. 先做骨架：`Refresh` / `Watch`、`ServerStatus`、`SessionList` / `SessionView` / `SessionAttach`、`DataSource`、`TerminalWrite`、`ClientKey`。`SessionView` 要满足 5.3 的要求。
4. 再做拓扑操作、history / format / pwd、`Sizer`、`OwnerWatcher`，按需实现 `FileSource`。新建 block 后调用 `ClaimCreated`，关闭后调用 `ForgetBlock`。
5. 在 `internal/architecture_test.go` 加上这个包的边界规则。
6. 测试：`server.New()` + `backend.Register` + `httptest`，用 `pkg/rex/client` 端到端调用。可以参考 `internal/backend/common_test.go` 里的 `oneSession` 和 `internal/backend/tmux/tmux_test.go`。测试不能碰正在运行的复用器和 Rex：用 fake，或者隔离的实例（tmux 用 `-L herdrex-test-<随机>`）。

## 10. 现状

命令行统一为 `herdrex BACKEND [--remote ssh://[USER@]HOST[:PORT][/SOCKET]] [OPTIONS]`，`herdrex` 单独运行等同于 `herdrex herdr`：

| 命令 | 后端 |
|---|---|
| `herdrex`、`herdrex herdr`（以及其下的 `test`） | `internal/backend/herdr`；`internal/e2e` 也测它 |
| `herdrex hc`（以及其下的 `test`） | `internal/backend/hc` |
| `herdrex tmux`（以及其下的 `test`） | `internal/backend/tmux` |

`cmd/herdrex` 里：

- `newHost(第一个参数)` 返回该后端的 `host`（`herdrOptions`、`hcOptions`、`tmuxOptions`），由它定义自己的参数（`addFlags`、`check`），并用 `open` 连上服务端、`Register` 后端。
- 其余流程是公共的 `serveHost`：监听、`--allow`、`--add-host`、注册到 `herdrex ls`、提供服务。
- `remoteTarget` 读 `--remote` 和 `--ssh-option`：`parseRemote` 按 Rex 的 ssh 地址规则解析 URL，端口变成 `ssh -p`，每个 `--ssh-option` 变成 `ssh -o`；URL 的路径写进 `hostInfo.socketFlag` 指的那个参数（`--herdr-socket`、`--tmux-socket`、`--hc-socket`），默认 `--port` 加 `sshPortOffset`。之后 `check(f, remote)` 检查各后端在远端不能用的参数。
- 带 `--remote` 时，`serveHost` 先 `openRemote` 建立共享的 SSH ControlMaster 连接（`remote`），再把它交给 `open`。`ssh -G HOST` 报出用户自己的 `controlpath` 时共用那条 master，退出时不 `-O exit`；否则用 `/tmp/herdrex-ssh-*` 下私有的 ControlPath：
  - Herdr 把远端的两个 socket 转发到本机（`herdr_remote.go`）。
  - tmux 经 `tmux.Target.Via` 把 tmux 命令和 control client 都跑在 SSH 上；先 `tmux.CheckVersion`，要求 3.2 及以上（顶层 `-N`、`attach-session -f`）。
  - hc 经 `hc.ExecDialer` 在远端跑 `hc connect`，默认目录用远端 home（`SetHome`）；`terminal.run` 因 cwd 不存在报 `spawn_failed` 时去掉 cwd 重试。
  - 三者都把 `Files` 设为 `remote.files()`，上传和下载落在远端；`Hostname` 设为远端 `uname -n`，pwd 的 `file://` URL 用它。
- 默认端口来自 `hostInfo.port`（herdr 7388、hc 7389、tmux 7390），带 `--remote` 时加 `sshPortOffset`（10000）。没给 `--port`、`--listen` 时 `options.autoPort` 为真，`candidatePorts` 在默认端口之后接上 7395–7400（带 `--remote` 时为 17395–17400），`listen` 用 `util.ListenPorts` 取第一个空闲的。
- 各后端的 `open` 填 `opened.where` 和 `opened.attach`：后端在哪里运行，以及用原生客户端连上去的命令（远端的经 `remote.attachCommand` 包成 `ssh -t`）。`serveHost` 启动时打印这两行。
