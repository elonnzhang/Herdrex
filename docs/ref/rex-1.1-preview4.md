# Rex 1.1.0-preview.4(API revision 65–69)跟进记录

在隔离的 Rex Server `1.1.0-preview.4`(commit `7d21151e83b8e4add3ca8c690a676058c9d47a90`，build 311，API revision 69)上实测，2026-12-25。由于 Rex.app 1.0.2(build 2522)内置的 revision 历史只到 64，`rex-revisions.{json,md}` 不含 65–69 的条目，以下变化由 `api list --json` 对比、WebSocket 降级握手实测与各方法调用实测确认。

## API revision 边界(实测)

用原始 WebSocket 分别以 `api_revision` 64–69 握手并调用新方法，原生 server 的 `revision_too_low` 回答如下：

| 方法 | 起始 revision | 低于该 revision 时的原生错误 |
|---|---:|---|
| `server.pairing.admit` | 66 | `revision_too_low`: `method "server.pairing.admit" needs API revision 66, but this connection uses revision N (the server supports 0 to 69)` |
| `server.focus_history.reverse` | 68 | `revision_too_low`: `method "server.focus_history.reverse" needs API revision 68, but this connection uses revision N (the server supports 0 to 69)` |
| `focus_history.reverse` | 19(保留旧名) | revision 64 与 69 均可正常调用 |

新字段只在协商版本为 69 时出现(见下),低于 69 的连接拿到的仍是旧形状。

## 新字段按协商版本下发(实测)

原生 preview.4 按连接协商的 revision 决定是否下发 preview.4 新增的元数据:同一 server 上分别以 revision 64–69 握手对比,revision 64–68 的 `block_creator.list`、`session.describe_block` 里没有 `api.keys`,方法没有 `action`(终端的 `clear`/`reset` 仍保留旧的 `actions` 数组);`client.keymap` 的 actions 没有 `keys`;`client.inspect` 里客户端声明的 action 也没有 `keys`(由调用方的 revision 决定,不是目标客户端)。只有 revision 69 才带这些字段。`help.all` 不按版本区分。

- 块方法(如 `terminal.input`、`terminal.drop`、viewer 的按键方法)不受 revision 限制:revision 31 的客户端调用也照常执行,和原生一致。
- Herdrex 在 `internal/backend/common/revision.go` 的 `APIForRevision` / `CreatorForRevision` / `CreatorsForRevision` 里按连接 revision 去掉 `keys` 和 `action`;`ClientInspect` 按调用方 revision 去掉声明 action 的 `keys`;`BlockCreatorList`、`WithViewerCreator`、三个后端的 `SessionDescribeBlock` 都经过它。

## 控制方法变化

### `server.focus_history.reverse`(revision 68)

- 与旧名 `focus_history.reverse` 完全同义，入参和出参 schema 相同(`session_id`、`not_session_id`、`window_id`、`not_window_id`、`cursor` -> `reversed`、`cursor`、`session_id`、`window_id`、`block_id`)。
- 原生 `focus_history.reverse` 说明改为："The former name of server.focus_history.reverse, which new code should call instead. Both do the same thing."
- Herdrex 在 `internal/backend/common/focus.go` 里由 `Common.ServerFocusHistoryReverse` 直接转调 `Common.FocusHistoryReverse`。

### `server.pairing.admit`(revision 66)

- 语义：让一台设备在不配对的情况下，直接以 guest 身份连到运行某个 block 的远端 server 打开 `/api/data` 数据流。
- 入参：`device_id`(必填)，可选成对传入 `session_id` + `block_id`。出参：`address`。
- 原生 `validation_notes` 明确规定：
  - 若 server 不支持配对，或该 block 就在当前 server 上，返回 `not_supported`；
  - 若省略 `session_id` / `block_id` 且请求帧没有 `forwarded_for`，返回 `bad_request`；
  - 调用失败时，客户端回退到现有连接打开数据流。
- 实测在配对关闭的隔离 server 上直接调用 `{}` 返回 `bad_request`：`without a block, the request must say which client the device is, in forwarded_for. To reach the server that runs a block, set session_id and block_id`。
- 实测（隔离 preview.4，已 attach 的会话）原生校验顺序与错误文本如下，Herdrex 在 `internal/backend/common/pairing.go` 的 `Common.ServerPairingAdmit` 里逐条对齐：
  1. `forwarded_for` 不是以 `client:` 开头：`bad_request: forwarded_for: client ID must start with "client:": "<value>"`（在其它校验之前；`forwarded_for` 是请求帧顶层字段，rev 46 起）。
  2. 给了 `session_id` 但当前连接没有 attach：`conflict: stream is not attached to session <sid>`。
  3. `session_id` 与 `block_id` 只给了一个：`bad_request: set session_id and block_id together, or neither`。
  4. 两者都给：未知 session 为 `session_not_found: session <sid> not found`；未知 block 为 `not_found: block not found: <bid>`；block 在本 server 上（Herdrex 的全部 block）为 `not_supported: the block runs on this server, so there is no other server to admit the device. Open the block's data streams on this connection`（不再校验 `device_id`）。
  5. 两者都不给且没有 `forwarded_for`：`bad_request: without a block, the request must say which client the device is, in forwarded_for. To reach the server that runs a block, set session_id and block_id`（即使 `device_id` 缺失或非法）。
  6. 有 `forwarded_for`：缺或空 `device_id` 为 `bad_request: device_id is required`；格式不对为 `bad_request: device_id is not a device ID. A device ID is "nodekey:" followed by 64 hex digits, as the pairing status shows it`；格式正确时原生会真正 admit，Herdrex 照旧回答 `not_supported: server.pairing.admit is not supported by this backend`(501)。
- 补充：生成层会先把整个入参按 schema 解码，所以字段类型错误（例如 `device_id` 传数字）在这份顺序之前就返回 `bad_request`，文本是 Go 的 JSON 解码错误，如 `json: cannot unmarshal number into Go struct field ServerPairingAdmitParams.device_id of type string`；上面的顺序只适用于能正常解码的输入。
- Herdrex 不实现配对功能（与 `server.pairing.open`/`confirm`/`reject`/`remove`/`close` 一致）；`dispatch_gen.go` 不再由生成层强校验 `device_id`，改由 handler 按原生顺序报错；revision < 66 返回 `revision_too_low`(400)。`pkg/rex/rex.go` 的 `Request` 增加 `forwarded_for`，`server.ForwardedFor(ctx)` 可取到原值。

## schema 与元数据变化

- **`block_creator.list` 与 `session.describe_block`：**
  - `api` 新增 `keys` 数组，每项 `{key, action, args?, title}`，列出该 block 类型的默认按键绑定。
  - `api.methods.<name>` 新增单数对象 `action`：`{title, description?, category?, keywords?, repeats?}`。终端的 `clear` 和 `reset` 同时保留原有 `actions` 数组与新的 `action` 对象；viewer 的 30 个按键方法带有 `action`（其中滚动和步进的 10 个方法带 `repeats: true`），且 `api.keys` 共 45 条。
  - 终端 `block_creator.list` 仍为 22 个方法（无 `api.keys`）；viewer `block_creator.list` 从 2 个方法增至 32 个方法（原有 `open`、`drop` + 30 个按键方法），`session.describe_block` 共 47 个方法（32 个 viewer 方法 + 15 个共用终端方法）和 45 条 `api.keys`。
- **`client.keymap` 与 `client.inspect`：**
  - `actions` 每项新增 `keys` 数组（`[{key, args?, title?}]`），列出该 action 的默认按键；`bindings` 每项新增可选字段 `block_type`。
  - Herdrex 的 `Common.ClientKeymap` 现在汇总当前 backend 通过 `BlockCreatorList` 宣告的全部 creator 方法，并按 `api.keys` 输出每个 block action 的默认 `keys`（无 Lua 配置，故不支持客户端重绑定，`bindings` 仍为空数组）。
- **`pairing` 状态：**
  - `server.status`、`session.bootstrap` 与配对方法的 `pairing` 对象新增可选 `guests` 列表（`{id, client_id, admitted_at, connected?}`）。
- **WebSocket 压缩（提交 `c979dcb`）：**
  - 实测原生 preview.4 server 在 `/api/control`（以及 `/api/data`）协商 `Sec-WebSocket-Extensions: permessage-deflate; client_no_context_takeover; server_no_context_takeover`。
  - Herdrex 在 `/api/control` 启用 `websocket.CompressionNoContextTakeover` 后，升级到 preview.4 更大的 `block_creator.list`（含 32 个 viewer 方法和 45 条 `keys`）压缩后仍远低于 `Rex.app`（CFNetwork）64 KiB 的入站 wire 限制。

## `--ts` 的 tailnet 身份（宿主机 tailscaled LocalAPI，实测）

Rex 的 tailnet 监听器（`--extra-listen tailnet://:7297`）不内嵌 Tailscale：它向宿主机 `tailscaled` 的 LocalAPI 询问每条连接是谁。实测（本机 `tailscaled` 的 socket `/var/run/tailscaled.socket`）：

- `/localapi/v0/status?peers=false` 给出 `Self.UserID`（uint64，如 `4571500060138285`）与 `Self.Tags`（如 `["tag:office"]`）。
- `/localapi/v0/whois?proto=tcp&addr=<ip:port>` 给出 `Node`（`Name`、`ComputedName`、`Tags`、`User`、`StableID`）与 `UserProfile`（`ID`、`LoginName`、`DisplayName`）。
- 被 tag 标记的主机没有 owner。原生在只认 owner 的模式下拒绝启动并报 `this host is tagged (tag:office); owner-only admission admits nobody; pass --tailnet-allow-identified`；加上 `--tailnet-allow-identified` 后 `server.status.listeners` 为 `transport: "tailscale"`、`admission: "tailscale_identified"`。原生拒绝本机自己的 tailnet 地址连接（403 `connection was not classified by its listener`），所以无法直接观察原生 principal 的实际值；字段形状取自 `rex-help.json` schema（`kind`/`transport`: `tailscale`，`display`，`remote_addr`，`user_id` 为字符串，`login_name`，`node`，可选 `tags`，`path` 含 `tailnet`）。

Herdrex 在 `pkg/util/tailnet.go` 用同一套 LocalAPI 实现：

- `--ts` 监听出 Tailscale 地址时，按平台常用路径找 Unix socket（`/var/run/tailscaled.socket`、`/var/run/tailscale/tailscaled.sock`、`/run/tailscale/tailscaled.sock`、`/tmp/tailscale/tailscaled.sock`、`/srv/tailscaled.sock`、`/perm/tailscaled/tailscaled.sock`、Synology 的两个路径），也可用 `--tailscaled-socket /PATH` 指定。macOS 上还会读 `/Library/Tailscale/ipnport`（符号链接，目标是端口号，如 `57875`），用同目录的只读 token `sameuserproof-ro-<port>`（没有时回退 `sameuserproof-<port>`）做 Basic auth 访问 `http://127.0.0.1:<port>/localapi/v0/...`，覆盖 Tailscale.app 的 LocalAPI。
- 一台机器可以同时跑多个 tailscaled（如 Homebrew 的 `tailscaled` 与 Tailscale.app 的，各在自己的 tailnet 里）：每个能回答 `status` 的实例都保留，请求按它到达的本机地址（`Self.TailscaleIPs`）找到所属实例只问它；认不出时按顺序问所有实例，404 换下一个，全部失败才拒绝。owner 比较用给出该身份的实例的 `Self.UserID`。
- 每条到达 Tailscale 本机地址的连接调用 `whois`；默认只放行本机 Tailscale 用户的非 tagged 设备（`admission: "tailscale_owner"`），`--tailnet-allow-identified` 放开给任何能被识别的调用方（`"tailscale_identified"`）。被 tag 标记的主机、以及 tailscaled 未登录的主机，在默认模式下同样拒绝启动并提示加 `--tailnet-allow-identified`。
- 放行的连接写入 `server.whoami` 的 principal：`kind`/`transport: "tailscale"`、`display`（`login_name`，没有时用 `node`，再没有用 `tailscale`）、`remote_addr`、`user_id`（十进制字符串；带 tag 的设备省略该字段）、`login_name`（`tagged-devices` 占位名留空）、`node`（`ComputedName`，否则去掉末尾点的 `Name`）、`node_id`（有稳定节点标识时带：`Node.StableID`，没有时用旧 `Node.ID` 的十进制字符串）、`path: ["tailnet"]`，有 tag 时带 `tags`。`--tailnet-allow-identified` 只认有非零 Tailscale 用户 ID（`UserProfile.ID` 或 `Node.User`），或有稳定节点标识（`StableID`/非零 `ID`）的连接；只有 `LoginName` 或只有节点名不算被识别（403）。principal 身份比较优先用稳定标识：带 tag 的设备按 `node_id`（没有稳定标识时才用节点名，改名后会变），无 tag 的用户按 `user_id`；有稳定 `node_id` 的设备改名不会改变身份。
- `tailscaled` 没装、找不到任何常用 socket，且未显式给 `--tailscaled-socket`/`--tailnet-allow-identified` 时，打印警告并回退旧行为（匿名放行，监听器仍报 `tcp`/`anonymous`）；找到了 socket 却答不上来、主机未登录 Tailscale 或被 tag 时拒绝启动（未登录与被 tag 的主机可加 `--tailnet-allow-identified`）。两个参数本身需要 Tailscale 地址，没有 `--ts` 时给出会报错。

## viewer 的 30 个按键方法

详见 [rex-viewer.md](rex-viewer.md) 的“Rex 1.1.0-preview.4 按键方法（实测）”一节。

## `terminal.drop`(实测)

在原生 preview.4 隔离 server 上逐项实测，Herdrex 在 `internal/backend/common/drop.go` 里对齐，三后端相同。终端的 `shell` flavor 声明 `ui:["terminal"]`、`drop:["file","directory","text/plain"]`。

- `text/plain`(mime 不分大小写)的 item 拼成一次 bracketed paste。`\n` 换成 `\r`;其他 C0 控制符和 DEL 换成空格;tab、CR 和 C1 字符保留。
- 文本合计 2097152 字节(2 MiB)可以，多一个字节拒绝。
- 路径用反斜杠转义后粘贴，ASCII 字母数字和 `._-/=,@+%:^` 以及非 ASCII 字符不转义，每个路径后跟一个空格。
- 不在本机的文件：回答里给 `drop:` ref,客户端经 `/api/data` 送来单文件 tar,桥接收下后粘贴副本的路径。数据流结束码：不是 tar 为 4006,文本不是合法 UTF-8 为 1011,ref 用过或不认识为 1008。
- 不在本机的文件夹：原生发 ref 拷过去，Herdrex 拒绝(`refused`)。
- Herdrex 的额外边界：终端 drop 的全服务同时等待内容的 `drop:` ref 最多 64 个（满了 `terminal.drop` 返回 `too_large` 413；viewer 的 drop ref 另有独立的 64 个上限，见 [rex-viewer.md](rex-viewer.md)），等待的内容合计最多 256 MiB（流上超过按 1011 结束）；发出 drop 的客户端断开或从该会话 detach、block 关闭时，未完成的 drop 作废并删掉已收的副本；多 item 的 drop 在所有 ref 都到齐后按 item 顺序一次粘贴，任一 ref 失败会撤掉整个 drop 及已收副本。

拒绝文本照抄原生：

| 情况 | 文本 |
|---|---|
| item 既不是文件、文件夹也不是文本 | `an item is not a file or folder, and a terminal only takes files and folders` |
| 文本和文件混在一次 drop 里 | `a terminal takes text or files in one drop, but not both` |
| 文本不是 UTF-8 | `the text is not valid UTF-8, so the terminal can't paste it` |
| 文本超过 2 MiB | `the text is larger than 2 MB, the most a terminal takes in one paste` |
| 路径里有控制字符或不可见字符 | `the path of "NAME" has a control character or an invisible character in it, and pasting it could run a command or hide part of the line` |
| 文件名不合法 | `cannot paste "NAME": it is not a name a file can have` |
| 不在本机的文件夹(Herdrex 独有) | `cannot paste NAME: a folder that is not on the machine the terminal runs on cannot be copied there` |

## viewer 在三个后端

hc、tmux、herdr 都能建 viewer,机制见 [rex-viewer.md](rex-viewer.md) 的“Herdrex 的实现”。viewer 只在本机且系统为 darwin/linux 时提供（需要 OpenTTY）；`--remote`、hc 的远端机器 host（含 `--multi-host` 派生的实例）以及 Windows、BSD 等其他系统都不宣告 viewer creator。

## 未纳入本次范围的项目

- `com.superlogical.fs`、音频、隧道、Lua 插件等 Herdrex 未实现的 block 类型。
- `client.keymap` 按客户端重绑定 block 按键(选做；已输出默认 `keys`)。
- 不在本机的文件夹 drop(见上)。
