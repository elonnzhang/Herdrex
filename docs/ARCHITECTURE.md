# Herdrex 架构

Herdrex 把一个终端复用器（`herdr`、herdr-core `hc`、`tmux`）当作 Rex host 提供给 Rex。本文从 Rex 协议层、`internal/backend` 抽象、三个具体后端到 `cmd/herdrex` 的命令行组装与周边组件，说明整个系统怎样拼起来。用法和部署见 [USAGE.md](USAGE.md)。

## 1. 分层

```text
cmd/herdrex  命令行、监听与访问控制（pkg/util）、--remote SSH、--multi-host、--daemon、
             本机注册表（internal/registry）、Rex 插件安装（plugin）
      │  为选定的后端创建 pkg/rex/server，并用 backend.Register 挂上去
      ▼
Rex.app / rex CLI
      │  rex.control.v1（WebSocket JSON）、rex.data.terminal.v1、rex.data.bytes.v1
      ▼
pkg/rex/server          连接、hello、事件 seq、attach、客户端在线状态、数据 ticket 和握手
      │                 （二进制帧编解码收口在 pkg/rex/termstream）
      │  每个 Rex 调用 -> 一个 server.Handler
      ▼
internal/backend        Backend 接口（每个 Rex 调用一个 Go 方法）、Methods 表、Register 分发、
      │                 Common（各后端共用的有状态逻辑）、Unsupported、IDs / Float / Files / RexEnv
      ▼
internal/backend/herdr  internal/backend/hc  internal/backend/tmux   具体后端：内嵌 Common，覆盖能做的方法
      │                    │                    │
      ▼                    ▼                    ▼
pkg/herdr/...           pkg/hc               pkg/tmux               各自协议的客户端，不知道 Rex
```

一句话：**backend 定义 Rex server 提供的能力，后端实现只回答「我的复用器怎么做到」。**

- `pkg/rex/server` 只做所有 Rex server 都一样的协议工作，不知道有哪些方法。
- `internal/backend` 知道 Rex 的全部方法（从 Rex 的 schema 生成），但不知道任何具体复用器。
- 后端包只知道自己的复用器，不处理 Rex 协议细节，也不重复实现各后端相同的逻辑。

## 2. 包和依赖规则

`internal/architecture_test.go` 的 `TestPackageBoundaries` 强制下面的导入边界：

| 包 | 职责 | 不得导入 |
|---|---|---|
| `pkg/rex`、`pkg/rex/server`、`pkg/rex/client`、`pkg/rex/termstream` | Rex 协议的类型、服务端、客户端、终端数据编码 | 任何复用器包、`internal`、`cmd` |
| `pkg/herdr/**`、`pkg/hc`、`pkg/tmux` | 各复用器的客户端 | `pkg/rex`、彼此、`internal`、`cmd` |
| `pkg/util` | 监听地址选择、局域网白名单、二维码、锁目录、SSH ControlMaster 和单连接多路复用转发 | `pkg/rex`、任何复用器包、`internal`、`cmd` |
| `internal/registry`（及整个 `internal/**`，含 `internal/e2e`） | 运行中桥接的本机注册表、端到端测试等内部包 | `cmd` |
| `internal/backend`（只查本层） | 接口、分发、`Common`、共用 ID/浮动层/文件工具、viewer | 任何复用器包、三个后端子包、`cmd` |
| `internal/backend/herdr` | Herdr 后端 | `pkg/hc`、`pkg/tmux`、另外两个后端、`cmd` |
| `internal/backend/hc` | hc 后端 | `pkg/herdr`、`pkg/tmux`、另外两个后端、`cmd` |
| `internal/backend/tmux` | tmux 后端 | `pkg/herdr`、`pkg/hc`、另外两个后端、`cmd` |
| `plugin` | 通过 `go:embed` 导出 `plugin/init.lua`，供 `herdrex rex install` 安装 | 独立叶包 |
| `cmd/herdrex` | 命令行、监听、远端连接、`--multi-host`、注册表、Rex 插件 | 无 |

后端之间互不导入。需要共用的逻辑放进 `internal/backend`；需要共用的协议代码放进对应的 `pkg/`。

除此之外，仓库里还有三条由自动化测试锁死的架构不变量：

- **数据流握手帧解析归属**（`internal/architecture_test.go` 的 `TestRexDataHandshakeFrameOwnership`）：对 `pkg/rex/server` 做 AST 污点分析，凡从 WebSocket `Read` 读出的二进制握手帧，不得在 `pkg/rex/server` 内直接按下标索引或切片拆解，必须交由 `pkg/rex/termstream` 解析。
- **已发布 Rex ID 稳定**（`internal/backend/ids_test.go` 的 `TestPublishedIDsStayStable`）：锁死 `backend.IDs` 的 UUID 命名空间和哈希输入格式，保证重构或升级后同一复用器对象的 `host_id`、会话、窗口、block ID 不变，避免 Rex.app 丢失已有会话或把同一服务认成新 host。
- **CI 依赖固定**（`internal/workflows_test.go` 的 `TestWorkflowActionsPinned`）：`.github/workflows/*.yml` 引用的第三方 GitHub Actions 必须固定到 40 位 commit SHA。

## 3. Rex 协议层：`pkg/rex`

`pkg/rex` 实现与复用器无关的 Rex 服务端协议、终端数据流编解码和 Go 客户端。

- **HTTP 入口与浏览器防护**（`pkg/rex/server/server.go`）：`Server.ServeHTTP` 提供四个路径：`/api/control`（`rex.control.v1` 控制面 WebSocket）、`/api/data`（`rex.data.terminal.v1` 和 `rex.data.bytes.v1` 数据面 WebSocket）、`/api/help` 和 `/llms.txt`。`trustedHost` 拦截带 `Origin` 头但 `Host` 不是 IP 地址或 `localhost`（含 `*.localhost`）的握手，防止浏览器 DNS rebinding；无 `Origin` 的 `rex` 和 Rex.app，以及 Unix socket 连接不受影响。设置 `HERDREX_TRACE=1` 会打开 `Server.Trace`，记录每条请求和事件。
- **控制连接、重连与出站队列**（`server.go`、`client.go`、`outbox.go`）：
  - `hello` / `welcome` 协商 `[APIMinRevision, APIRevision]`（当前 7 到 69）。断开后服务端保留 `savedClient` 60 秒（`reconnectTTL`），同一 principal 凭 `reconnect_token` 重连可恢复原 `client_id` 及 `client.keymap` 声明的动作。
  - 单条控制连接上的请求按到达顺序串行执行。所有出站消息交由每连接独立的 `outbox` 协程写出，事件在入队时分配单连接递增的 `seq`；单条事件序列化超过 `rex.MaxMessageBytes` 时原位替换为同 `seq` 的 `event_dropped`（不跳号、不断连）；积压超过 8 MiB（`maxBacklog`）时只断开该慢客户端，不影响其他客户端。
- **幂等、会话挂载与焦点历史**（`idempotent.go`、`focus.go`）：
  - `HandleIdempotent` 按 `(principal, method, idempotency_key)` 缓存成功结果 5 分钟（key 上限 128 字节），客户端换连接重试也能拿到同一次结果。
  - `Client.Attached(sid)` 严格区分单会话挂载（`session.attach` / `session.bootstrap`）和全局事件订阅（`session.attach_all`）：开数据流和声明 block 所有权都要求显式挂载到该会话。
  - `focusHistory` 按 client ID 和 principal 双键保存最近 256 条焦点位置（最多保留 256 个客户端），使用全 server 统一的递增游标，供 `Common.FocusHistoryReverse` 逐步回退。
- **数据流 ticket 与 `termstream`**（`data.go`、`pkg/rex/termstream`）：
  - `data.connect`、`UploadTicketSession` 和 `DownloadTicketSession` 签发 16 字节随机 ticket，有效期 60 秒，核销一次即失效（即使后续校验拒绝也不重用），并核对兑换方与申请方的 principal 一致；绑定会话的上传和下载 ticket 会在客户端 detach 该会话时一并撤销。
  - `/api/data` 通过 `termstream.ParseHello` 解析二进制 `HELLO`，返回含随机非零 64 位 `nonce` 的 32 字节 `WELCOME`，然后交给 `DataSource`（终端流，写帧上限 `termstream.MaxFrame` 64 KiB，并 `CloseRead` 忽略客户端上行消息）或 `UploadStream`（单帧上限 32 MiB）。终端流支持 `RESUME`：同一流断开后 60 秒内，凭 token 与绝对字节偏移从 2 MiB 环形缓冲续传（`resume.go`）；`rex.data.bytes.v1` 的字节流仍是一次性的，收到 `RESUME` 回 `RejectUnknownTicket`。
  - `pkg/rex/termstream` 用带该连接 `nonce` 的 APC 序列 `\x1b_rex1;<nonce>;<json>\x1b\\` 在终端输出流中内嵌 `resize`、`theme`、`child_exited` 控制帧（其他 nonce 的 APC 当作普通程序输出，`Decoder` 支持跨帧重组）；还内嵌了捕获自真实 Rex 的 80x24 空 Ghostty 快照 `BlankSnapshot`，供无原生快照的后端（`hc`、`tmux`）在起流时打底。
  - `pkg/rex/client` 是同协议的 Go 客户端，用于端到端测试以及 `herdrex rex hc` 调用运行中的桥接。

## 4. Backend 接口

`Backend` 是一个大接口，按类别内嵌小接口（`backend.go`、生成的 `api_gen.go`）：

```go
type Backend interface {
	Server; Platform; Session; Window; Block; Layer; Focus
	Ownership; Client; Hosts; Target; Terminal; Viewer
	Data  // DataSource：data.connect 的数据流
	Hooks // ClientGone、ClientDetached
}
```

| 类别 | 方法数 | 内容 |
|---|---|---|
| Server | 5 | status、version、stop、config_reload、plugin_restart |
| Platform | 13 | pairing（含 `server.pairing.admit`）、tailscale、apple 权限（Herdrex 一律不支持） |
| Session | 11 | list、view、attach、create、destroy、bootstrap、标签、排序 |
| Window | 8 | new_window、close、focus、移动、标签 |
| Block | 13 | new_split、new_block、open_items、detach_block、close、swap、move、zoom、resize_pane、list_blocks、creator.list、标签、描述 |
| Layer | 7 | new_layer、close、raise/lower、resize、state |
| Focus | 6 | focus_block、focus_direction、上一个/下一个 pane、focus_history.reverse（含 `server.focus_history.reverse`） |
| Ownership | 2 | own_block、disown_block |
| Client | 8 | keymap、perform、reply、inspect、action、key、set_script、undo_close |
| Hosts | 3 | hosts.list / put / remove |
| Target | 2 | target.resolve / complete |
| Terminal | 23 | `block.event` 和 22 个终端 block 方法：write、input、drop、resize、size、format、clear、reset、title、pwd、process、upload、download、list_dir、blob、clipboard 等 |
| Viewer | 32 | viewer.open / drop 与 30 个按键方法（三后端共用 `backend.Viewers`） |

约定：

- **每个 Rex 调用对应一个 Go 方法**，参数和结果是从 schema 生成的类型（`types_gen.go`）：

  ```go
  SessionView(ctx context.Context, c *server.Client, p *SessionViewParams) (*SessionViewResult, error)
  ```

  没有参数的调用省掉 `p`；没有结果的调用只返回 `error`。返回 `*rex.Error` 时原样发给客户端。
- **终端 block 方法**多一个 `BlockTarget{SessionID, BlockID}` 参数，比如 `TerminalWrite(ctx, c, t, p)`。它们同时以 `block.method`（`method` 字段带或不带 `terminal.` 前缀）和顶层名字（如 `terminal.write`）两种形式可调。
- **后端发给 Rex 的事件也是类型**。终端 block 事件的 payload 从 `terminal_creator.json` 的 `api.events` 生成（`events_gen.go`），和方法结果同形的复用同一个类型：`ProgramStatusChanged.Record` 就是 `program_status` 的记录，`ProcessChanged.Foreground` 就是 `process` 的 `Child`。schema 里没有的 session 事件（`block_created`、`block_closed`、`session_view_changed` 等）手写在 `events.go`，照原生 Rex 的字段。后端用 `SendBlockEvent`、`SendSessionEvent`、`EmitSession*` 发送，事件名来自 payload 的类型，所以发不出 creator 没列出的事件。
- **有 7 个调用不经过 Backend**，由 `pkg/rex/server` 自己回答：`server.whoami`、`help.all`、`client.list`、`client.set_label`、`session.detach`，以及 `data.connect` 的 ticket 校验部分（之后交给 `DataSource`）。`block.method` 由 Register 按 block 的 creator 分发给 Terminal 或 Viewer 方法。

## 5. 分发：Methods 表和 Register

生成代码里有两张表：

- `Methods`（`api_gen.go`）：每个 Rex 调用一行，记录 Rex 名字、Go 方法名、所属接口、`Since`（加入它的 API revision，低于这个 revision 的连接收到 `revision_too_low`）、`Idempotent`（是否接受 `idempotency_key`）、`ServedBy`、`BlockMethod`。
- `handlers` 和 `blockMethods`（`dispatch_gen.go`）：每个调用一段「解码并调用」的代码：先检查必填字段（缺了返回 `bad_request: X is required`；只有 `viewer.filter` 和 `viewer.show_view` 走 `decodeSchema`，按原生校验报 `validating input: validating root: required: missing properties: ["text"]` / `["view"]`），再解码成参数类型，调用 Backend 方法，结果为 nil 时发 `{}`。

`backend.Register(srv, b)` 把一个后端挂到 server 上：

1. 如果 `b` 内嵌了 `Common`，把 `srv` 和 `b` 本身绑进去（`Common.Srv`、`Common.Self`）。
2. `srv.Data = b.DataSource`，`srv.OnDisconnect = b.ClientGone`，`srv.OnDetach = b.ClientDetached`。
3. 遍历 `Methods`，用 `HandleSince` / `HandleIdempotent` 注册每个调用；会移动焦点的调用（`focusMoving`，如 focus_*、new_split、open_items、close_window、block.close）外面包一层 `trackFocus`，在调用前后记录调用者的焦点位置，供 `focus_history.reverse` 使用；`session.attach` 外面包一层 `trackAttach`，记录客户端最近进入的会话（`clientSession`），让 `focus_history.reverse` 在客户端尚未移动焦点前知道先查哪个会话。
4. 注册 `block.method` 和每个终端、viewer 方法的顶层名字；`block.method` 先按 block 的 creator 选方法表（viewer 还能调 15 个共用终端方法）。
5. `srv.SetHelp` 装入内嵌的 `rex-help.json`，作为 `help.all` 和 `session.help` 的内容。

后端从不自己调用 `srv.Handle`。新增 Rex 调用时只需重新生成，编译器会指出哪些后端缺方法（嵌了 `Common` 的后端会自动得到 `not_supported` 的默认实现）。

## 6. Unsupported、Common 与共用组件

### 6.1 Unsupported

`Unsupported`（`unsupported_gen.go`）对每个方法都返回 `not_supported`，`DataSource` 也返回 `not_supported`，两个 hook 什么都不做。它让「不支持」成为默认值：后端只覆盖自己能做的方法。

### 6.2 Common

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
| 焦点历史 | focus_history.reverse，以及 Register 的焦点记录 | 每个客户端最近进入的会话（焦点历史条目存在 `pkg/rex/server` 里） |
| owner 和尺寸仲裁 | own_block（take / request）、disown_block、terminal.resize / size | block 的 owner、排队等待的客户端、每个客户端想要的尺寸 |
| 上传、下载、列目录 | terminal.upload_begin / download_begin / list_dir | 进行中的上传批次（单文件 256 MiB、每批 64 个、空闲 5 分钟过期、未起流保留 65 秒、全服务在途内存总上限 256 MiB） |
| blob 和剪贴板 | terminal.blob_read / clipboard_read | 每个 block 的 blob（保留 5 分钟、上限 16 MiB）和 OSC 52 剪贴板内容（保留 2 分钟、上限 4 MiB） |
| 杂项 | server.version、server.config_reload、session.help、block_creator.list、hosts.*、client.set_script、client.undo_close、terminal.ports、program_resume_records、平台类调用 | instance id、配置 generation |

客户端断开时 `Common.ClientGone` 清掉它的 perform、上传、等待内容的 drop、owner 和尺寸记录；离开一个会话时 `ClientDetached` 交出它在该会话的 block 和未完成的 drop。后端如果覆盖这两个 hook，必须在里面调用 `b.Common.ClientGone` / `b.Common.ClientDetached`。

### 6.3 后端要为 Common 提供的

`Common` 通过 `Self` 调用这些方法，后端必须实现得正确：

| 方法 | Common 用它做什么 |
|---|---|
| `SessionView` | 校验 block 属于会话；未实现 `FocusPlacer` 时读 `active_window_id` 和各窗口的 `focused_block_id` 记录焦点。视图里的 `blocks[].owner` 用 `b.Owner(blockID)` 填 |
| `SessionFocusBlock` | focus_history.reverse 跳回去时调用；必须同时激活 block 所在窗口 |
| `TerminalPwd` | list_dir、上传、下载里相对路径的基准；没有就用 home |
| `TerminalWrite` | 上传完成后写入 `ESC[200~路径 路径ESC[201~`；后端要把它当作一次粘贴投递 |

可选接口，后端实现了 `Common` 才会用：

| 接口 | 作用 |
|---|---|
| `Sizer{BlockSize, ApplyBlockSize}` | Common 仲裁出尺寸后，用它读和应用 block 的实际尺寸；没实现时 terminal.resize 返回 `not_supported` |
| `OwnerWatcher{OwnersChanged}` | owner 变化后通知后端，让会话 revision 前进并发 `session_view_changed` |
| `FocusPlacer{FocusPlace}` | 记录焦点时代替 `SessionView`，读活动窗口和它的焦点 block；结果必须和视图一致。Herdr 从 snapshot 读，省掉每个窗口一次 `layout.export` |
| `FileSource{BlockFiles}` | block 的文件不在本机时（比如经 SSH 的远端后端或 `hc` 远端机器），返回那边的 `Files`；默认用本机的 `LocalFiles` |
| `UploadLimit{MaxUploadSize}` | `Files` 能存的单文件上限比 Common 的小时实现（如 `hc` 远端机器的 8 MiB 上限） |

后端在合适的时机调用 `Common` 的这些方法：

| 方法 | 什么时候调用 |
|---|---|
| `WantSize(c, blockID, size)` | `session.create` 等布局参数指定了新 block 的期望尺寸时先记下来，等 block 出现在视图里后由 `ClaimCreated` 一并生效 |
| `ClaimCreated(c, sid, blockIDs...)` | 新建的 block 出现在视图里之后。Common 把它们交给创建者，发 `block_owner_changed`（reason `create`），应用 owner 的尺寸 |
| `ForgetBlock(blockID)` | block 关闭后，清掉它的 blob、剪贴板、owner 和尺寸记录 |
| `Page(block, content, maxBytes)`、`PutBlob` | 给 format 结果分页，大段文本存成 blob |
| `ClipboardWritten(sid, block, b64)` | 解析出 OSC 52（`OSC52Parser`）后，保存内容并发 `clipboard_written` |
| `InstanceID()`、`ConfigGeneration()` | 填 server.status，保证和 client.keymap 报的一致 |
| `TerminalCreator(hostID)` | 需要 terminal creator 描述时 |

### 6.4 `internal/backend` 的其他共用组件

- **`IDs` 与 `Float`（`ids.go`）**：`NewIDs(host)` 以固定 UUID 命名空间对 `"host/" + host` 做 SHA-1 生成 `HostID`（Rex.app 按 `host_id` 合并同一 host），再以 `HostID` 为命名空间对 `kind + "/" + native` 做 SHA-1 生成 `session:<uuid>`、`window:<uuid>`、`block:<uuid>`，并维护内存反向表 `Native(rexID)`。UUIDv5 保留给确定性 ID。`Bind` 只接受与当前 host、kind 和原生 ID 匹配的 UUIDv5，即使冷启动时尚未登记其他对象，持久化的 ID 也无法抢占它们的确定性 ID。新建对象可以先用 `NewRex(kind)` 取一个预分配的 UUIDv7 ID，创建后经 `Bind(kind, native, rexID)` 绑定（`ValidRexID` 校验 `<kind>:<uuid>` 形式）：原生对象保留最先绑定的 ID，改绑别的 ID 会失败，已属于其他对象的 ID 不会被抢占；绑定后该对象原先的确定性 ID 失效，`UnbindIf` 只在当前绑定仍是给定 ID 时解绑，供迟到的清理使用。`Float`（`LayerID`、`PaneID`、`Bounds`、`Minimized`）是各后端共用的浮动层记录。
- **Rex 环境变量（`rexenv.go`）**：`RexEnv` 保存 `REX_SERVER`、`REX_SESSION`、`REX_BLOCK`，`InjectRexEnv` / `InjectRexEnvAny` 把它们补进新建终端的环境变量，调用方显式设置的同名变量优先，空值不写；`TERM_PROGRAM` 不写，各后端保留自己的。`LocalRexServer` 给本机终端选 `REX_SERVER`（依次优先 Unix socket、回环地址、primary 监听、任意监听）；`RemoteRexServer` 给 `--remote` 或 hc 远端机器上的终端选非回环地址，优先已放行的 primary 监听，否则取 Tailscale 地址（`100.64.0.0/10` 或 `fd7a:115c:a1e0::/48`），都没有时为空（不注入）。
- **Rex 模型与 `Tracker`（`model.go`、`track.go`）**：后端把原生状态转换成 `Model`，即 Rex 形状的快照：会话、窗口（视图里的窗口、图层、布局、焦点、缩放，不含 owner）和每个 block 的标题、目录、尺寸、前台进程、程序状态。`Tracker` 保存上次告诉 Rex 的状态，从新模型算出签名、revision 和会话、block 事件，并提供 `session.view`（叠加 owner）和 `Bump`。`ResolveTargets`、`CompleteTargets`（`targets.go`）和 `BootstrapTickets`（`bootstrap.go`）也只读模型。设计见 [rex-model.md](rex-model.md)。三个后端都用它。
- **`Files`（`files.go`）**：抽象终端所在机器的文件系统（`Store`、`OpenDownload`、`ListDir`、`HomeDir`），默认实现为本机 `LocalFiles`；经 `--remote` SSH 时由 `cmd/herdrex/sshupload.go` 提供远端实现，`hc` 后端另按本机/远端机器分流。
- **`Viewers`（`viewers.go`、`viewer_drop.go`）**：viewer block 的共用实现。后端实现 `ViewerHost`（viewer 的 socket、opener、建分屏、block 尺寸），`Viewers` 负责 socket 目录校验与清扫、经 Unix 控制 socket 转发 `open`/`drop`/30 个按键方法、接收 `drop:` 数据流（单次上限 256 MiB），并在 `block_creator.list` 与 `session.describe_block` 里按 revision 补上 viewer creator 及其 API。
- **文本与转义工具**：`OSC52Parser`（`osc52.go`）从终端字节流提取 OSC 52 剪贴板写入；`TrimTrailingSpaces`、`StripANSI`、`ANSIToHTML`（`text.go`）用于 `terminal.format` 和历史输出；`TerminalCreator(hostID)` / `ViewerCreator(hostID)` 解析内嵌的 `terminal_creator.json` 与 `viewer_creator.json`。

## 7. 三个后端

| | herdr | hc（herdr-core） | tmux |
|---|---|---|---|
| 包 | `internal/backend/herdr` | `internal/backend/hc` | `internal/backend/tmux` |
| 协议客户端 | `pkg/herdr/jsonapi`（JSON API）、`term`（直连终端协议）、`endpoint`、`cli` | `pkg/hc`（分帧 JSON-RPC 与多路流） | `pkg/tmux`（命令行和 `tmux -C` control mode） |
| Rex 会话 | herdr workspace | 由终端的标签、启动目录推出；远端机器以 `@machine/<session>` 命名 | tmux session |
| Rex 窗口 | herdr tab | `rex.window` / `herdr.tab` 标签，否则每个根终端一个 | tmux window |
| Rex block | herdr pane（终端或 viewer） | hc 终端（子孙终端压平进根终端的窗口），终端或 viewer | tmux pane（终端或 viewer） |
| 浮动层 | Herdr 没有，后端在内存 `floats` 里维护，pane 仍留在 Herdr 布局中 | 后端维护的覆盖层，尽量持久化到 `hc` 的 `doc.set("herdrex")` | 单独的 tmux window，`@rex_float_*` 用户选项记录它浮在哪个窗口上 |

三个后端共用这套骨架：

- **快照、签名和 revision。** `Refresh` 读一次复用器的完整拓扑，算出每个会话视图的签名；签名变了，revision 前进，发 `session_view_changed`，有增删时发会话创建、销毁事件。`Watch` 订阅复用器的变化通知并触发 Refresh，`Poll`（5 秒）定时 Refresh 兜底，并通过 `stale` 和 `asked` 时间戳合并已在途的刷新。后端自己发起的修改调用之后 `settle`：刷新一次，如果视图没变就主动把 revision 往前推，保证调用结果里的 revision 一定新于调用前。起始 revision（`rev0` / `nextRev`）取启动时的毫秒时间戳 `time.Now().UnixMilli()`，避免重启后 revision 回退被 Rex.app 忽略。
- **ID 命名空间。** 三个后端都用 `backend.NewIDs(host)` 映射原生 ID：Herdr 用 API socket 的绝对路径（`--remote` 下是按远端目标固定生成的本地转发路径）；hc 用 `"hc/" + coreID + "/" + scope`（`scope` 为 `"all"`、`"local"` 或远端机器名）；tmux 用 `"tmux/" + serverID`（`--remote` 下加 `host:` 前缀）。经桥接新建的会话和 block 用 `NewRex` 预分配 ID，并在原生状态里持久化：Herdr 用 workspace 的 metadata token `rex_session` 和 pane 的 `rex_block`，hc 用终端标签 `rex.session_id` / `rex.block_id`，tmux 用会话选项 `@rex_session_id` 和 pane 选项 `@rex_block_id`；刷新时读回并 `Bind`，herdrex 重启后目标程序拿到的 `REX_SESSION` / `REX_BLOCK` 仍指向同一个会话和 block。
- **Rex 环境变量。** 三个后端新建非 viewer 终端时（包括 `new_layer`）都会注入 `REX_SERVER`、`REX_SESSION`、`REX_BLOCK`（实现见 6.4），其中会话和 block 的 ID 就是上一条里预分配并持久化的 ID；viewer 不带这些变量。
- **数据流。** `DataSource` 为每个 block 返回一个服务函数：先送出当前屏幕（无原生快照的后端先发 `termstream.BlankSnapshot` 打底），再持续转发输出，并把客户端发来的输入写回复用器。连接的复用粒度随复用器而异。
- **viewer。** 三个后端共用 `internal/backend/viewers.go` 的 `Viewers`：viewer 是一个跑 `herdrex view --control SOCK` 的终端（`session.open_items` 的 items 经 socket 旁的 `SOCK.items` 清单传入，短路径列表仍附在 `--` 之后），桥接经那个 Unix 控制 socket 执行 `open`、`drop` 与 30 个按键方法。viewer 只在 block 所在机器就是 Herdrex 所在机器时才有（`--remote` 和 hc 的远端机器 host 都没有），并且只在 darwin/linux 上提供（需要 OpenTTY）；其他系统（Windows、BSD 等）不宣告 viewer。

### 7.1 Herdr 后端（`internal/backend/herdr`、`pkg/herdr`）

- **双 socket 客户端**：`pkg/herdr/jsonapi` 连 `herdr.sock` 读 `Snapshot`、执行布局和拓扑方法、订阅拓扑与 agent 状态变化；`pkg/herdr/term` 连配对的 `herdr-client.sock` 跑直连终端帧协议。另有 `pkg/herdr/endpoint` 实现 generation 1 客户端表面协议，`pkg/herdr/cli` 封装 socket 查找与隔离 server 启停。
- **终端 hub、回滚与鼠标选区**（`hub.go`、`history.go`、`mouse.go`）：每个 pane 最多开一条 `term.Conn`，按 pane 串行起停（`turns`），慢终端只阻塞自己所在的 pane。首个连接拿到控制权（`control=true`）；若外部直连客户端已控制该 pane，自动退回只读观察（`control=false`，尺寸改动不生效）。新数据流加入已有 hub 时，先推送已缓存的回滚行，再发一次当前尺寸的 `Resize` 让 Herdr 回送完整帧。滚轮像素偏移累计满整行后转为回滚命令；左键拖拽在后端合成选区文本，大选区写入 `PutBlob` 后发 `selection_copied`。
- **布局转换、浮动层模拟与双层缩放**（`window.go`、`convert.go`、`layers.go`）：Herdr 只有平铺布局树（`convert.go` 转为 Rex split 树）。浮动层只保存在内存 `floats` 表（按 tab 存 `[]backend.Float`），pane 本身不离开 Herdr 布局，生成 Rex 视图时将其摘出放进顶层浮动层。Rex.app 在 `float_block` 或归位后会立刻自动发一次把缺口旁分割比重置为 0.5 的 `resize_pane`；因为 Herdr 侧窗格并未移走，后端在浮动或归位后 500ms（`rebalanceWindow`）内忽略同一客户端紧接着发来的那一次 `resize_pane`，保住其余平铺窗格的宽度。平铺层缩放（`tiledZoom`）和浮动层缩放（`floatZoom`）按 tab 独立维护。
- **焦点直读、分发与通知**（`handlers.go`、`sync.go`、`nav.go`、`events.go`）：实现 `FocusPlacer` 直接从内存 `Snapshot` 读活动 tab 和焦点 pane，省去每次焦点移动时对各窗口调 `layout.export`。`WatchStatus` 跟踪 pane 内 agent 状态，在开启 `--notify` 时于进入 `blocked` 或无人注视下进入 `done` 时发 `desktop_notification`。
- **Rex 环境与 ID token**（`rexids.go`、`ops.go`）：create/createTab/splitPane 在 `refreshMu` 下调用后端方法并立即绑定预分配的会话/block ID，解锁后上报 metadata token：`workspace.report_metadata` 写 `rex_session`（挂在 workspace 上，随 workspace 存活，不随 pane 移动），`pane.report_metadata` 写 `rex_block`；失败重试两次（`not_found` 不重试），仍失败只记日志。刷新时先由 `registerIDs` 给快照里每个对象登记确定性 ID，再由 `bindRexIDs` 读 token 绑定，token 因而不能抢占别的对象的 ID；`fresh()` 只接受不早于请求时刻的快照，避免过期快照恢复已清理的绑定；创建后到首次刷新前就消失的对象由 `pending` 表在下一份快照里按原 ID 解绑。

### 7.2 hc（herdr-core）后端（`internal/backend/hc`、`pkg/hc`）

- **单连接多路复用与信用流控**（`pkg/hc`）：通过 `UnixDialer`、`CommandDialer`（本地 `hc connect` 管道）或 `ExecDialer`（远端 SSH 运行 `hc connect`）接入。一条连接上同时承载 JSON-RPC 调用、事件订阅与多路终端字节流，每路流有字节窗口信用流控（初始 1 MiB credit，消费满 256 KiB 补发，相邻小数据块合并至 64 KiB）。
- **四级拓扑自动推导**（`topology.go`）：`hc` 原生只维护扁平终端列表、标签、启动目录、父子关系和远端 `machine`，`Resolve` 每次从实时事实推导出不可变快照 `World`：
  1. **Machine**：`ScopeMachine == ""` 时单端口聚合本机和所有非 `temporary` 远端机器，远端会话显示名加 `@<machine>/` 前缀；设了 `ScopeMachine`（`--multi-host`）时只包含 `"local"` 或指定远端机器。
  2. **Session**：优先 `rex.session` 标签，其次只读兼容 `herdr.space`，再退回到根终端不可变的启动目录 `cwd`（本机经 `gitCache` 向上找 `.git` 仓库名，否则取目录名），终端内 `cd` 不会引起会话漂移。
  3. **Window**：优先 `rex.window` / `herdr.tab` 标签，否则每个根终端一个窗口；父终端退出后因 `--outlive-parent` 存活的孤儿子终端自动提升为独立窗口。修改窗口或会话标签时，整组终端上的对应标签一并更新。
  4. **Block**：根终端下的所有后代压平进同一窗口（深层节点保留 `a > b` 路径标题），新终端按 Master-Stack 规则自动插入 BSP 分屏树；在 Rex 中主动分屏时传 `no_parent: true` 和 `no_notify: true`，既不向父 shell 注入 `<hc>` 通知，关闭窗格时也不会连坐杀掉兄弟窗格。
- **增量布局覆盖层与持久化**（`layout.go`、`backend.go`）：分屏比例、焦点、双层缩放、会话/窗口自定义顺序和浮动层保存在内存覆盖层中，刷新时用 `pruneTree` 自动剪除已退出终端并折叠单子分支。变更后防抖写入 `hc` 核心文档 `doc.set("herdrex")`（限定 `ScopeMachine` 时用 `"herdrex-" + ScopeMachine`，各实例互不覆盖），`Close` 时兜底同步刷盘。
- **控制流与观察流分离**（`hub.go`、`data.go`）：`termHub` 为每个活跃终端维持一条控制流（`observe=false`，无观察者后空闲 30 秒回收），负责零延迟输入、PTY resize、鼠标模式追踪和 `OSC52Parser` 剪贴板提取；每个连入的 Rex `DataSource` 先发 `termstream.BlankSnapshot`，再各自开一条独立的 `hc` 观察流（`observe=true`）拿完整历史回放和首屏重绘，互不干扰已在看的客户端；程序退出时带真实退出码发送 `ChildExited`。
- **按机器分流的文件操作与目标补全**（`files.go`、`target.go`）：`BlockFiles` 按 block 所在机器分流：本机终端 `<= 8 MiB` 的上传走 `hc terminal.put` 暂存，更大文件走 `Backend.Files`（本机或 `--remote` SSH 文件）；挂载在 `hc` 上的远端机器实现 `UploadLimit`（单文件上限 8 MiB），上传走 `terminal.put`，列目录和下载走 `machine.exec` 执行受控 shell 脚本（stdout 上限 8 MiB）。`target.resolve` 与 `target.complete` 由 `internal/backend` 从模型回答。
- **Rex 环境与 ID 标签**（`ops.go`、`backend.go`）：新建非 viewer 终端时注入 `REX_SERVER` / `REX_SESSION` / `REX_BLOCK`（block ID 预分配），并给终端打上 `rex.block_id` 标签，会话已有绑定的 Rex ID 时还带上 `rex.session_id`；刷新时对每个 block 的这两个标签分别尝试 `Bind`，某个标签无效或冲突不会挡住后面的 block。终端对外可见后，hc 后端记录待确认的 block ID。匿名会话的 ID 等最后一个初始窗口创建后再确认。若随后请求的首份成功快照中已找不到相应对象，后端按原 ID 解绑，避免同项目的新会话沿用旧 ID。`session.transfer_window` 把窗口移到别的会话时，把会话的 `rex.session_id` 一并改写到移入的终端。

### 7.3 tmux 后端（`internal/backend/tmux`、`pkg/tmux`）

- **session 级 control hub 与保序尺寸流**（`hub.go`、`data.go`、`pkg/tmux/control.go`）：tmux 的 `%output` 只发给所属 session 的客户端，因此每个 tmux session 共用一条 `tmux -C` control client。数据流起流时先发 `termstream.BlankSnapshot`，再通过 `SubscribeAndCapture` 在同一条有序流里抓取当前屏幕（`PaneCapture` 历史行及主/备屏内容）并持续转发 `%output`；`%layout-change` 和 `%output` 在同一个有序的流里，数据流照这个顺序发 resize，程序按新尺寸画的内容总是落进同样大小的终端，输出同时经 `OSC52Parser` 提取剪贴板事件。
- **布局解析与用户选项持久化**（`pkg/tmux/layout.go`、`pkg/tmux/types.go`、`topology.go`、`target.go`）：`pkg/tmux/layout.go` 把 tmux 原生布局串解析成嵌套分屏比例树。会话、窗口、pane 自定义标签和浮动层都存在 tmux 原生用户选项里（`@rex_session_label`、`@rex_win_key`、`@rex_label`）；每个浮动层是单独一个 tmux window 里的 pane，用 `@rex_float_parent`、`@rex_float_layer`、`@rex_float_bounds`、`@rex_float_min`、`@rex_float_z` 记录它浮在哪个窗口上及位置状态，因此重启后仍在，原生 tmux 客户端也能看到。`target.resolve`、`target.complete` 和 `session.bootstrap` 的数据票据由 `internal/backend` 的 `ResolveTargets`、`CompleteTargets`、`BootstrapTickets` 按模型回答。
- **tmux 命令与输入优化**（`pkg/tmux/client.go`、`input.go`）：每起一个 `tmux` 进程要几十毫秒，走 SSH 更久。`WatchTopology` 运行期间，`CLIDriver` 的命令改由它的 control client 执行，结果从 `%begin`/`%end` 取。含换行的参数在 control mode 里放不进一行，仍起进程；命令没写进去连接就断了，也退回起进程。`kill-*` 关掉这个 client 自己的 session 时，tmux 先答完再让它退出，之后发出的命令得不到回答：只读的命令和 `kill-*` 这时再起进程跑一遍，`kill-*` 报找不到目标算已经关掉；其他命令不知道跑没跑过，照实报错。输入短的用 `send-keys -H` 一个键一个键地打，256 字节起改用 `set-buffer` 加 `paste-buffer -S -r` 粘贴：tmux 打 4 KiB 要约 30 ms，粘贴约 3 ms。粘贴和 tmux 自己的粘贴一样直接交给程序，pane 在 copy mode 里也一样；含 NUL 的输入放不进 tmux 字符串，仍然打键。
- **Rex 环境与 ID 选项**（`spawn.go`、`viewers.go`）：新建 session/window/split 时预分配会话/block ID，注入 pane 的环境变量，并把 ID 写到 `@rex_session_id`（session）和 `@rex_block_id`（pane）选项，刷新时读回并绑定。`new-session -e` 会把环境变量留在 tmux session 环境里被后续 pane 继承，所以创建后立即用 `set-environment -u` 清掉本次注入的键（调用方显式传入的键保留）；viewer 的命令行包一层 `/usr/bin/env -u REX_SERVER -u REX_SESSION -u REX_BLOCK`，既不继承也不注入 Rex 环境。
- **共享窗口尺寸仲裁**（`clients.go`）：herdrex 的 control client 带 `ignore-size`，只要有原生客户端 attach 在同一个窗口上，tmux 就忽略它的尺寸。`internal/backend/tmux/clients.go` 因此自己决定尺寸：`watchClients` 每 250ms 用 `list-clients` 读原生客户端的终端有没有焦点（`client_flags` 里的 `focused`，需要 tmux 3.3 及以上、开着 `focus-events`）和它最近一次按键或获得焦点的时间（`client_activity`，精确到秒），Rex 的输入和新尺寸记为 Rex 的使用时间。原生客户端的终端有焦点、5 分钟内用过、而且用得不比 Rex 早时，窗口归原生客户端：恢复窗口原来的 `window-size`，交还给 tmux 自己的规则；否则用 `resize-window` 把窗口固定到 Rex 要的尺寸，先记下原来的 `window-size`。所以切到 Rex.app 时原生终端失去焦点，窗口很快换成 Rex 的尺寸，切回去又换回来，两边都不用按键。终端不报告焦点时，它的客户端一直算有焦点，规则退回到「最后使用的一端」。最后一个原生客户端离开后，窗口回到 Rex 的尺寸；后端退出时恢复所有被改过的 `window-size`。Rex 对同一窗口的每个 block 分别发 resize，逐个生效会让三个 pane 的窗口连缩三次、其中两次是没人要的尺寸，所以 `ApplyBlockSize` 只记下尺寸，等这个窗口 20ms 内不再有新请求（最多等 60ms）再按所有 block 的最新尺寸改一次；`terminal.size` 会先把待改的尺寸生效。`size_changed` 由刷新时看到的 pane 实际尺寸发出，所以和数据流里的尺寸始终一致。

## 8. 一次调用的完整路径

以 `session.new_split` 为例：

1. Rex 客户端发请求。`pkg/rex/server` 按连接顺序取出，检查 API revision，找到 Register 注册的 handler。
2. 这个调用会移动焦点，`trackFocus` 先调 `Common.focusIn` 记下调用者当前的焦点（实现了 `FocusPlacer` 的后端直接走 `FocusPlace` 从快照读，否则调 `Self.SessionView`）。
3. `dispatch_gen.go` 里的代码检查必填字段，解码成 `SessionNewSplitParams`，调用 `b.SessionNewSplit`。
4. 后端让复用器分屏，`settle` 拿到新视图和 revision，调用 `b.ClaimCreated` 把新 block 交给调用者。
5. `trackFocus` 通过 `Common.focusIn` 再记一次焦点；结果编码后发回。视图变化事件发给所有 attach 了这个会话的客户端。

数据流：客户端拿到 ticket 后连 `data.connect`，`pkg/rex/server` 校验 ticket、完成握手，然后调用 `b.DataSource`。终端数据用 `pkg/rex/termstream` 编码。上传和下载的字节流（`rex.data.bytes.v1`）由 `Common` 处理，不经过后端。

## 9. 跟随 Rex 的版本

`internal/backend` 对应 Rex 的一个具体版本，版本信息记录在 `pkg/rex/api/methods_gen.go`：

```go
RexVersion     = "1.1.0-preview.4"
RexCommit      = "7d21151e..."
APIRevision    = 69
APIMinRevision = 7
SchemaSHA256   = "690ed3e8..."
```

升级到新的 Rex：

1. `tools/apidoc/update-rex.sh REX_BIN`：用新的 rex 起一个使用独立 HOME 的临时 server，导出它的 API schema 到 `rex-help.json`，再运行 `tools/apidoc/gogen.py` 重新生成八个 `*_gen.go`：`pkg/rex/api` 的 `events_gen.go`、`methods_gen.go`、`types_gen.go`，`pkg/rex/client/api_gen.go`，`pkg/rex/server` 的 `api_gen.go`、`dispatch_gen.go`、`unsupported_gen.go`，以及 `internal/backend/aliases_gen.go`。正在运行的 Rex 不受影响。
2. gogen.py 会列出新增和删除的方法。新方法要在 gogen.py 的 `CATEGORIES` 里归类；如果新方法要求更高的 revision，加进 `SINCE`。revision 升高时手动修改 `pkg/rex/rex.go` 的 `rex.APIRevision`。
3. 编译。签名变了的方法、缺失的方法，编译器会逐个指出到具体后端。
4. schema 里没有 `output_schema` 的调用会被生成成只返回 error。实际有结果的要登记进 gogen.py 的 `UNTYPED_RESULT`（目前只有 `session.help`），生成为 `json.RawMessage`。Rex 哪天给它补上了 schema，gogen.py 会报错，提示删掉这条登记。

生成的文件不要手改。

## 10. 新增一个后端

1. 在 `pkg/` 下写复用器的客户端，只依赖标准库。
2. 新建 `internal/backend/<name>`：`type Backend struct{ backend.Common; ... }`，构造时用 `backend.NewIDs(...)` 生成稳定的 ID 表，设置 `b.Version`（server.version 报的 rex_version）和 `b.HostID = ids.HostID`。
3. 先做骨架：`Refresh` / `Watch`、`ServerStatus`、`SessionList` / `SessionView` / `SessionAttach`、`DataSource`、`TerminalWrite`、`ClientKey`。`SessionView` 要满足 6.3 的要求。
4. 再做拓扑操作、format / pwd、`Sizer`、`OwnerWatcher`，按需实现 `FileSource` 和 `FocusPlacer`。新建 block 后调用 `ClaimCreated`，关闭后调用 `ForgetBlock`。
5. 在 `cmd/herdrex` 实现 `host` 接口（加进 `hostNames`、`newHost` 与 `internal/registry` 的 `Backend` 常量），接入统一的命令行参数、监听、`--remote`、`--daemon`、`test` 子命令与注册表。
6. 在 `internal/architecture_test.go` 加上新包的边界规则。
7. 测试：`server.New()` + `backend.Register` + `httptest`，用 `pkg/rex/client` 端到端调用。可以参考 `internal/backend/common_test.go` 里的 `oneSession` 和 `internal/backend/tmux/tmux_test.go`。测试不能碰正在运行的复用器和 Rex：用 fake，或者隔离的实例（tmux 用 `-L herdrex-test-<随机>`）。

## 11. 命令行、远端连接与周边组件

命令行统一为 `herdrex BACKEND [--remote ssh://[USER@]HOST[:PORT][/SOCKET]] [OPTIONS]`，`herdrex` 单独运行等同于 `herdrex herdr`：

| 命令 | 后端 |
|---|---|
| `herdrex`、`herdrex herdr`（以及其下的 `test`） | `internal/backend/herdr`；`internal/e2e` 也测它 |
| `herdrex hc`（以及其下的 `test`） | `internal/backend/hc`；`internal/e2e` 也测它 |
| `herdrex tmux`（以及其下的 `test`） | `internal/backend/tmux`；`internal/e2e` 也测它 |

### 11.1 `host` 组装与 `--remote`

`cmd/herdrex` 里：

- `newHost(第一个参数)` 返回该后端的 `host`（`herdrOptions`、`hcOptions`、`tmuxOptions`），由它定义自己的参数（`addFlags`、`check`），并用 `open` 连上服务端、`Register` 后端、把退出时要清理的动作压进 `undoStack`（退出时后进先出执行）。
- 其余流程是公共的 `serveHost`：监听、`--allow`、`--add-host`、注册到 `herdrex ls`、提供服务。
- `remoteTarget` 读 `--remote` 和 `--ssh-option`：`parseRemote` 按 Rex 的 ssh 地址规则解析 URL，端口变成 `ssh -p`，每个 `--ssh-option` 变成 `ssh -o`；URL 的路径写进 `hostInfo.socketFlag` 指的那个参数（`--herdr-socket`、`--tmux-socket`、`--hc-socket`），默认 `--port` 加 `sshPortOffset`。之后 `check(f, remote)` 检查各后端在远端不能用的参数。
- 带 `--remote` 时，`serveHost` 先 `openRemote` 建立共享的 SSH ControlMaster 连接（`remote`），再把它交给 `open`。`ssh -G HOST` 报出用户自己的 `controlpath` 时共用那条 master，退出时不 `-O exit`；否则用 `/tmp/herdrex-ssh-*` 下私有的 ControlPath：
  - **Herdr**（`herdr_remote.go`、`pkg/util/sshtunnel.go`、`pkg/util/sshmux.go`）：`reachHerdr` 把远端的两个 socket 转发到本机，按顺序尝试（1）ControlMaster Unix socket 转发 `ssh -L`、（2）单条 SSH 会话跑一段远端 Perl 脚本多路复用所有 socket 连接、（3）Herdr 自带的 `remote-api-bridge` 与 `remote-client-bridge`（每连接一个 SSH 会话）。每一步建立后都会 `Ping` 实测 API socket（防止跳板机接受 `-L` 却拒绝 `direct-streamlocal` 通道）；本地转发目录由 `util.LockDir` 按 `host + "\x00" + remoteSocket` 哈希加锁，既防重复起桥，也保持本地 socket 路径跨重启不变（从而保持 Rex `HostID` 稳定）。
  - **tmux**：经 `tmux.Target.Via` 把 tmux 命令和 control client 都跑在 SSH 上；先 `tmux.CheckVersion`，要求 3.2 及以上（顶层 `-N`、`attach-session -f`）。
  - **hc**：经 `hc.ExecDialer` 在远端跑 `hc connect`，默认目录用远端 home（`SetHome`）；`terminal.run` 因 cwd 不存在报 `spawn_failed` 时去掉 cwd 重试。
  - 三者都把 `Files` 设为 `remote.files()`（`sshupload.go`），上传和下载落在远端；`Hostname` 设为远端 `uname -n`，pwd 的 `file://` URL 用它。
- 默认端口来自 `hostInfo.port`（herdr 7388、hc 7389、tmux 7390），带 `--remote` 时加 `sshPortOffset`（10000）。没给 `--port`、`--listen` 时 `options.autoPort` 为真，`candidatePorts` 在默认端口之后接上 7395 到 7400（带 `--remote` 时为 17395 到 17400），`listen` 用 `util.ListenPorts` 取第一个空闲的。
- 各后端的 `open` 填 `opened.where` 和 `opened.attach`：后端在哪里运行，以及用原生客户端连上去的命令（远端的经 `remote.attachCommand` 包成 `ssh -t`）。`serveHost` 启动时打印这两行。

### 11.2 `hc --multi-host` 多实例监管

`herdrex hc --multi-host`（`cmd/herdrex/hc.go`）中，主端口上的 `hc.Backend` 设 `ScopeMachine = "local"` 只暴露本机终端，同时 `opened.extra` 启动 `multiHostSupervisor` 订阅并轮询 `hc` 的机器列表，为每台非 `temporary` 远端机器动态起停独立的 `rex/server` 和 `hc.Backend(ScopeMachine = machine)`。TCP 模式下各远端机器的端口持久化在 `$XDG_STATE_HOME/herdrex/hc-ports.json`；`--listen unix:///PATH` 模式下在同一目录派生 `<stem>-<machine>.sock`。在 darwin/linux 上，只有主端口的本机实例（`ScopeMachine` 为空或 `"local"`，且不是 `--remote`）宣告 viewer creator；每台远端机器派生的实例不宣告 viewer，也不能建 viewer。

### 11.3 监听、访问控制与 `--daemon`

- **网络暴露与白名单**（`cmd/herdrex/host.go`、`pkg/util/net.go`）：HTTP 模式默认只绑 `127.0.0.1`；`--ts` 追加 `100.64.0.0/10` Tailscale IPv4 地址（日志反查 MagicDNS 名），并发给 listener 状态 `transport: "tailscale"`；`--lan` 追加局域网地址，但未配 `--allow` 时拒绝所有局域网来访（返回 403）。`--allow-for` 到期后不仅拒新连接，还会主动关闭此前靠白名单放行的连接，回环和 Tailscale 地址上的来访不受影响。`--listen unix:///PATH` 则单独绑定权限 `0600` 的 Unix socket。
- **Tailnet 身份**（`pkg/util/tailnet.go`）：到达 Tailscale 地址的连接经宿主机 `tailscaled` 的 LocalAPI（`status` 与 `whois`，自动找常用 Unix socket，macOS 上还包括 Tailscale.app 的 `ipnport` LocalAPI，或用 `--tailscaled-socket` 指定）识别调用方。一台机器可以跑多个 tailscaled（如 Homebrew 的与 Tailscale.app 的）：每个能回答的实例都保留，连接按它到达的本机 Tailscale 地址（`Self.TailscaleIPs`）找到所属实例，认不出时按顺序问所有实例。默认只放行本机 Tailscale 用户的非 tagged 设备（`tailscale_owner`），owner 比较用给出该身份的实例的用户；`--tailnet-allow-identified` 放开给任何 Tailscale 能识别的调用方（`tailscale_identified`）；被 tag 的主机、以及未登录 Tailscale 的主机，在 owner 模式下拒绝启动。放行的连接得到 `tailscale` principal，写进 `server.whoami`。只有找不到任何 tailscaled LocalAPI、且两个参数都没给时，才打印警告并回退匿名放行，监听器如实报 `tcp`/`anonymous`；找到了 LocalAPI 却答不上来时拒绝启动。两个参数都需要 Tailscale 地址，没有 `--ts` 时报错。
- **后台守护就绪握手**（`cmd/herdrex/daemon.go`）：`--daemon` 以 `Setsid` 拉起自身子进程，通过 `ExtraFiles` 传入 `HERDREX_READY_FD` 管道。子进程连上后端并完成端口监听后写入 `ready\n`，父进程才返回并打印 PID 和日志路径；如果子进程启动失败退出，父进程从日志文件新增偏移把错误输出回显到标准错误。

### 11.4 本机注册表、`herdrex rex hc` 与 Rex 插件

- **本机注册表**（`internal/registry`、`cmd/herdrex/bridges.go`、`rexhc.go`）：每个运行中的桥接在 `$XDG_STATE_HOME/herdrex/bridges/<pid>.json` 以临时文件加 `Rename` 原子写入自身记录（PID、版本、监听 URL、后端类型、本地或转发 socket、SSH 主机、日志路径），退出时删除。`registry.All` 读取时校验 PID 存活且进程名为 `herdrex`，顺手清掉被强杀留下的陈旧文件。`herdrex ls`、`herdrex stop`、`herdrex rex hc`（联动 `pkg/hc` 和 `pkg/rex/client` 做终端查询、跨会话聚焦跳转与清理）以及 Rex 插件都靠这份注册表发现运行中的桥接。
- **Rex 插件**（`plugin/plugin.go`、`plugin/init.lua`、`cmd/herdrex/rexplugin.go`）：`plugin` 包用 `go:embed` 把 `plugin/init.lua` 编进二进制。`herdrex rex install` 将其写到 Rex 配置目录旁的 `plugins/herdrex/init.lua`，并在主 `init.lua` 的 `-- >>> herdrex >>>` / `-- <<< herdrex <<<` 受管块里通过 `dofile` 加载，同时写入一行 `plugin/init.lua` 源码的 SHA-256 前缀注释。因为 Rex 缓存 keymap 时只计算主 `init.lua` 的哈希而不追踪 `dofile` 目标，这行注释保证插件更新后执行 `rex config reload` 一定会触发 Rex.app 刷新命令面板动作。
