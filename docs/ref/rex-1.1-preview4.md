# Rex 1.1.0-preview.4(API revision 65–69)跟进记录

在隔离的 Rex Server `1.1.0-preview.4`(commit `7d21151e83b8e4add3ca8c690a676058c9d47a90`，build 311，API revision 69)上实测，2026-12-25。由于 Rex.app 1.0.2(build 2522)内置的 revision 历史只到 64，`rex-revisions.{json,md}` 不含 65–69 的条目，以下变化由 `api list --json` 对比、WebSocket 降级握手实测与各方法调用实测确认。

## API revision 边界(实测)

用原始 WebSocket 分别以 `api_revision` 64–69 握手并调用新方法，原生 server 的 `revision_too_low` 回答如下：

| 方法 | 起始 revision | 低于该 revision 时的原生错误 |
|---|---:|---|
| `server.pairing.admit` | 66 | `revision_too_low`: `method "server.pairing.admit" needs API revision 66, but this connection uses revision N (the server supports 0 to 69)` |
| `server.focus_history.reverse` | 68 | `revision_too_low`: `method "server.focus_history.reverse" needs API revision 68, but this connection uses revision N (the server supports 0 to 69)` |
| `focus_history.reverse` | 19(保留旧名) | revision 64 与 69 均可正常调用 |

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
- Herdrex 不实现配对功能（与 `server.pairing.open`/`confirm`/`reject`/`remove`/`close` 一致），在 `PlatformHandler` 下缺省由 `Unsupported` 回答 `not_supported`(501)；缺少 `device_id` 时由生成层 `dispatch_gen.go` 返回 `bad_request`(400)；revision < 66 返回 `revision_too_low`(400)。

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

## viewer 的 30 个按键方法

详见 [rex-viewer.md](rex-viewer.md) 的“Rex 1.1.0-preview.4 按键方法（实测）”一节。

## 未纳入本次范围的项目

- `com.superlogical.fs`、音频、隧道、Lua 插件等 Herdrex 未实现的 block 类型。
- `terminal.drop` 接受 `text/plain`（最大 2 MB）一次性粘贴（选做，留待后续）。
- `client.keymap` 按客户端重绑定 block 按键（选做；已输出默认 `keys`）。
- tmux 和 herdr 后端的 viewer（它们原本不创建 viewer）。
