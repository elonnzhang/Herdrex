# Rex / herdr / hc / tmux 能力差异矩阵与演进评估

本文以 **Rex Server 1.0.1（API revision 31，最低兼容 revision 7）** 为基准，逐一梳理原生 **Rex** 与 Herdrex 三个后端（**herdr** 0.9.5、**hc** / herdr-core、**tmux** 3.2+）之间的真实能力差异，并给出逐项的 **可行性、优先级（必要性）与核心技术难点** 评估：涵盖 1.0.1 的全部 **102 个公开 API**（82 个 Control API + 20 个 Terminal Block API）。第 2、3 节的 102 项清单就是这个 revision 31 基线。

Herdrex 现已跟进 **Rex 1.1.0-preview.4（API revision 69）**。相对 1.0.1 的增量是：4 个新 Control API（`server.plugin_restart`、`session.open_items`、`server.pairing.admit`、`server.focus_history.reverse`）、2 个新终端方法（`terminal.input`、`terminal.drop`）与 viewer creator 的 32 个 block 方法（`open`、`drop` + 30 个按键方法）；`api.Methods` 现在共 140 个方法。它们的实现情况见 [§3.1](#31-rex-110-preview2-新增)、[§3.2](#32-rex-110-preview4-新增) 与 [rex-1.1-preview4.md](ref/rex-1.1-preview4.md)；此外还有 2 个 Snapshot 通道新 API、11 个终端创建参数（Spawn Options）、5 种输入事件、11 种输出事件以及 Data Plane 与系统级能力。

> **说明**：本文面向 Herdrex 当前代码实现（`pkg/rex/server`、`internal/backend/common`、`internal/backend/herdr`、`internal/backend/hc`、`internal/backend/tmux`、`pkg/{herdr,hc,tmux}`），所有状态标注与缺陷说明均经源码逐行核实。

---

## 图例

### 现状标记

| 标记 | 含义 |
|---|---|
| ✅ | **完整 / 原生支持**：语义与原生 Rex 基本一致，且由后端/协议层真实落地（微小可选字段或边界详见备注） |
| 🟡 | **部分支持 / 桥接模拟**：可用，但存在参数限制、功能缺口、内存态不持久、代码缺陷或语义受限 |
| ⚠️ | **降级 / 空桩响应**：请求不会报 `not_supported`，但返回空结果、`unsupported` 状态、无实际副作用，或仅预留转发代码而上游未推送 |
| ❌ | **不支持**：返回 `not_supported` 错误（或无对应能力） |

### 可行性与优先级标记

| 维度 | 取值与含义 |
|---|---|
| **可行性** | `已完整`（无需改）/ `可完整实现`（Herdrex 侧可彻底补齐）/ `可部分增强`（可显著改善但仍有边界）/ `上游阻塞`（需上游 herdr / herdr-core / tmux 改协议或受物理限制）/ `架构不适用`（与无状态终端桥接定位无关） |
| **优先级** | `P0`（高 ROI 缺陷修复或必做缺口）/ `P1`（直接影响 Rex.app/CLI 核心体验）/ `P2`（有价值但非阻塞）/ `P3/WontFix`（与桥接定位冲突或投入产出极低） |

---

## 1. 总览与模型差异

### 1.1 102 个 API 支持概览

| 分类 | API 数量 | Rex（原生） | herdr | hc | tmux |
|---|---:|---|---|---|---|
| Control API — Server | 6 | 6 ✅ | 4 ✅ / 1 ⚠️ / 1 ❌ | 4 ✅ / 1 ⚠️ / 1 ❌ | 4 ✅ / 1 ⚠️ / 1 ❌ |
| Control API — Platform（Apple/Pairing/Tailscale） | 12 | 12 ✅ | 12 ❌ | 12 ❌ | 12 ❌ |
| Control API — Hosts | 3 | 3 ✅ | 1 ⚠️ / 2 ❌ | 1 ⚠️ / 2 ❌ | 1 ⚠️ / 2 ❌ |
| Control API — Session | 12 | 12 ✅ | 12 ✅ | 12 ✅ | 12 ✅ |
| Control API — Window | 8 | 8 ✅ | 7 ✅ / 1 ❌ | 7 ✅ / 1 🟡 | 8 ✅ |
| Control API — Block | 14 | 14 ✅ | 9 ✅ / 3 🟡 / 2 ❌ | 9 ✅ / 3 🟡 / 2 ❌ | 9 ✅ / 3 🟡 / 2 ❌ |
| Control API — Layer（浮动层） | 7 | 7 ✅ | 7 🟡 | 7 🟡 | 7 🟡 |
| Control API — Focus | 5 | 5 ✅ | 5 ✅ | 5 ✅ | 5 ✅ |
| Control API — Ownership | 2 | 2 ✅ | 2 ✅ | 2 ✅ | 2 ✅ |
| Control API — Client & Scripting | 10 | 10 ✅ | 5 ✅ / 3 🟡 / 1 ⚠️ / 1 ❌ | 5 ✅ / 3 🟡 / 1 ⚠️ / 1 ❌ | 5 ✅ / 3 🟡 / 1 ⚠️ / 1 ❌ |
| Control API — Target | 2 | 2 ✅ | 2 ✅ | 2 ✅ | 2 ✅ |
| Control API — Data Plane | 1 | 1 ✅ | 1 🟡 | 1 🟡 | 1 🟡 |
| Terminal Block API | 20 | 20 ✅ | 9 ✅ / 7 🟡 / 2 ⚠️ / 2 ❌ | 6 ✅ / 10 🟡 / 2 ⚠️ / 2 ❌ | 9 ✅ / 7 🟡 / 2 ⚠️ / 2 ❌ |
| **合计** | **102** | **102 ✅** | **55 ✅ / 21 🟡 / 5 ⚠️ / 21 ❌** | **52 ✅ / 25 🟡 / 5 ⚠️ / 20 ❌** | **56 ✅ / 21 🟡 / 5 ⚠️ / 20 ❌** |

### 1.2 核心概念映射对比

| 维度 | Rex（原生） | herdr | hc（herdr-core） | tmux |
|---|---|---|---|---|
| **Session** | 原生 Session | Herdr Workspace | 由终端标签（`rex.session` / `herdr.space`）或根终端启动目录（git 仓库名/目录名）推导；远端机器带 `@machine/` 前缀 | tmux Session |
| **Window** | 原生 Window (tab) | Herdr Tab | 由 `rex.window` / `herdr.tab` 标签推导，否则每个根终端一个窗口 | tmux Window |
| **Block** | 原生 Block (pane)（支持多种 Creator） | Herdr Pane（终端和 viewer） | hc Terminal（子孙终端压平进根终端窗口；终端和 viewer） | tmux Pane（终端和 viewer） |
| **布局树** | 原生 BSP 分屏树 + 独立浮动层树 | Herdr 原生平铺树；浮动层仅在桥接内存中模拟 | 桥接层维护 BSP 树与浮动层，防抖持久化到 `doc.set("herdrex")` | tmux 原生布局串解析为树；浮动层为独立 tmux window（`@rex_float_*` 选项持久化） |
| **状态持久化** | Rex Server 内存（随进程生命周期） | 拓扑/布局/标签/排序存 Herdr；浮动层与双层缩放仅存桥接内存，重启丢失 | 终端标签存 hc；窗口布局/浮动层/active/自定义标签及 session/window 排序（`want_sess_ord`/`win_ord`）均持久化在 hc `doc`；仅空会话（`emptySess`）存内存、重启丢失 | 拓扑/布局/标签/浮动层及 session 排序（`@rex_session_order`）均存 tmux 原生与 `@rex_*` 选项，重启可恢复；仅单 pane/浮动缩放存内存 |
| **多机 / 远端** | 原生支持 SSH / Tailscale / 配对 | 通过 `herdrex herdr --remote ssh://...` 隧道转发 | 原生聚合多台 `hc` machine（单端口或 `--multi-host` 分端口），也支持 `--remote ssh://...` | 通过 `herdrex tmux --remote ssh://...` 远端执行 |
| **跨客户端尺寸仲裁** | 原生 Owner 机制 | `common.Common` 仲裁 + controlling hub 调 PTY（外部 Herdr 客户端占用时退为观察模式，无法调尺寸且不自动升级） | `common.Common` 仲裁 + hc 控制流直调 PTY（无活跃 hub 时仅内存缓存，延迟到下次开 hub 生效） | `common.Common` 仲裁 + `watchClients` 与原生 tmux 客户端 250ms 焦点仲裁（20–60ms 合并窗口级 resize） |

---

## 2. Control API 完整清单（全部 82 个）

### 2.1 Server（6 个）

| # | API | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 1 | `server.status` | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回 PID、`instance_id`、`host_id`、`started_at`、`session_count`、API rev 69/min 7、监听地址；`tailscale.state` 固定 `"disabled"`（`--ts` 复用宿主机网卡 + `tailscaled` LocalAPI，非内嵌 `tsnet`）；tailnet 监听器报 `transport: "tailscale"` 与 `admission: "tailscale_owner"`/`"tailscale_identified"` |
| 2 | `server.version` | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回 `herdrex*` 版本、VCS 构建信息、平台与 API rev 69/min 7 |
| 3 | `server.whoami` | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回当前连接的 `{principal, account}`（符合 Rex schema；`client_id`/`label`/`connected_at` 属于 `client.list`）。回环/LAN/Unix 为 `anonymous`；`--ts` 且 `tailscaled` 可用时 Tailscale 连接为 `kind`/`transport: "tailscale"`，带 `user_id`（带 tag 的设备省略）、`login_name`（`tagged-devices` 占位名留空）、`node`、可选 `node_id`（有稳定节点标识时带）、`path`（tagged 设备另带 `tags`），按 `tailscale_owner` 或 `tailscale_identified` 准入（identified 要求非零 Tailscale 用户 ID 或稳定节点标识，仅登录名/节点名拒绝） |
| 4 | `server.stop` | 各自后端 | ✅ | ❌ | ❌ | ❌ | 可完整实现 / P3-WontFix | 先校验 `if_idle`（有会话或 >1 客户端返 `409 conflict`）再返 `not_supported`。**难点/取舍**：无鉴权网络监听下暴露远端停服存在安全风险，且在 `--multi-host` 与宿主复用器间存在语义歧义，应在本机执行 `herdrex stop` |
| 5 | `server.config_reload` | `common` | ✅ | ⚠️ | ⚠️ | ⚠️ | 架构不适用 / P3-WontFix | 无 `init.lua` 配置；仅递增 `config_generation` 并广播空 `keymap_changed`（`hash=""`）。透传重载宿主 `.tmux.conf`/`config.toml` 语义不匹配且有意外副作用 |
| 6 | `help.all` | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回按已注册 handler 过滤的内嵌 `rex-help.json`（同步提供 HTTP `/api/help` 与 `/llms.txt`） |

#### 附注：Rex 1.1 新增 Control API（4 个，API rev 31 没有）

| API | 现状 | 可行性 / 优先级 | 说明与核心难点 |
|---|---|---|---|
| `server.plugin_restart` | `not_supported`（rev 44 起；更低 revision 返 `revision_too_low`） | 架构不适用 / P3-WontFix | Herdrex 不运行 Rex 服务端插件宿主进程，无重启目标 |
| `session.open_items` | ✅ 三后端（rev 59 起；更低 revision 返 `revision_too_low`） | 已完整 / — | 在 opener 旁分屏新开 `com.superlogical.viewer` block，跑 `herdrex view`。只在本机（且为 darwin/linux）做：`--remote` 和 hc `--multi-host` 的远端机器 host 下没有 viewer creator，调用返回 `not_supported`（`with` 显式指定 viewer flavor 时是 `not_found`）；`hc` 聚合时 opener 在远端机器上则返回 `refused`。机制与限制见 [rex-viewer.md](ref/rex-viewer.md) |
| `server.pairing.admit` | `not_supported`（rev 66 起；更低 revision 返 `revision_too_low`） | 架构不适用 / P3-WontFix | 不实现设备配对；按原生顺序校验 `forwarded_for`、session/block 与 `device_id` 后返 `not_supported`，见 [rex-1.1-preview4.md](ref/rex-1.1-preview4.md) |
| `server.focus_history.reverse` | ✅ `common`（rev 68 起；更低 revision 返 `revision_too_low`） | 已完整 / — | 与旧名 `focus_history.reverse` 同义，转调同一实现 |

---

### 2.2 Platform — Apple / Pairing / Tailscale（12 个）

| # | API | Since | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---:|---|---|---|---|---|---|---|
| 7 | `server.apple.privacy_status` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 架构不适用 / P3-WontFix | macOS App TCC 权限探测；Herdrex 是跨平台 CLI 守护进程，调用私有框架会破坏纯 Go 构建 |
| 8 | `server.apple.grant_file_access` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 架构不适用 / P3-WontFix | macOS 沙盒文件授权（Security-Scoped Bookmarks）；CLI 进程无 GUI 弹窗上下文 |
| 9 | `server.pairing.open` | rev 30 | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 可完整实现 / P3-WontFix | 需在 `pkg/rex/server` 整套引入设备密钥库、配对状态机、TLS 与 principal 鉴权；Herdrex 定位用网络边界（`127.0.0.1`/Unix `0600`/`--ts`/`--allow`）替代。`server.pairing.admit` 已按原生顺序校验 `forwarded_for`/`session_id`+`block_id`/`device_id` 后返 `not_supported`（见 [rex-1.1-preview4.md](ref/rex-1.1-preview4.md)） |
| 10 | `server.pairing.confirm` | rev 30 | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #9 / P3-WontFix | 返回 `not_supported`（低版本 client 返 `revision_too_low`） |
| 11 | `server.pairing.reject` | rev 30 | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #9 / P3-WontFix | 同 #10 |
| 12 | `server.pairing.remove` | rev 30 | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #9 / P3-WontFix | 同 #10 |
| 13 | `server.pairing.close` | rev 30 | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #9 / P3-WontFix | 同 #10 |
| 14 | `server.tailscale.enable` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 可完整实现 / P3-WontFix | 引入内嵌 `tsnet` 会使二进制膨胀 20–30MB+ 且与宿主机 `tailscaled` 冲突；Herdrex 已有 `--ts` 复用宿主机网卡 |
| 15 | `server.tailscale.disable` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #14 / P3-WontFix | 同 #14 |
| 16 | `server.tailscale.login` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #14 / P3-WontFix | 同 #14 |
| 17 | `server.tailscale.logout` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #14 / P3-WontFix | 同 #14 |
| 18 | `server.tailscale.rename` | — | `Unsupported` | ✅ | ❌ | ❌ | ❌ | 同 #14 / P3-WontFix | 同 #14 |

---

### 2.3 Hosts（3 个）

| # | API | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 19 | `hosts.list` | `common` | ✅ | ⚠️ | ⚠️ | ⚠️ | 架构不适用 / P3-WontFix | 恒返 `{hosts: [], diagnostics: []}`。Herdrex 自身是被连接的远端 host，托管二级 hosts 会与本机 Rex Server 注册表产生双源冲突 |
| 20 | `hosts.put` | `common` | ✅ | ❌ | ❌ | ❌ | 架构不适用 / P3-WontFix | 返回 `not_supported`（无多跳代理需求） |
| 21 | `hosts.remove` | `common` | ✅ | ❌ | ❌ | ❌ | 架构不适用 / P3-WontFix | 校验 `id` 非空后返回 `not_supported` |

---

### 2.4 Session（12 个）

| # | API | 特性 | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|---|
| 22 | `session.list` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回全部活跃会话；`hc` 远端机带 `@machine/` 前缀；`tmux` 过滤仅含 `Dead` pane 的会话 |
| 23 | `session.view` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回完整窗口、图层、布局树、block 列表、owner 与 revision；`herdr` 实时拉取各 tab `layout.export`；`tmux` 用 `reconcileRatios` 抑制整数格抖动 |
| 24 | `session.attach` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 挂载会话并返回初始视图，记录客户端焦点会话并广播 `client_connected` |
| 25 | `session.attach_all` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 支持 `event_scope`（`"all"` / `"session"`），订阅全服会话变更与跨会话事件 |
| 26 | `session.detach` | — | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 解除挂载、吊销会话数据票据，并经 `ClientDetached` 释放 owner 与在途上传 |
| 27 | `session.bootstrap` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 合并 `server.status` + `attach_all` + 选定/批量 `attach` + 最多 8 条可见块 `data_tickets` 签发 |
| 28 | `session.create` | Idempotent | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可部分增强 / P1-P2（见 §4） | 支持 `label`（`hc` 支持 `@machine/name` 定向建会话）、多 `initial_windows` 与嵌套分屏回滚；**边界在 Spawn Options**（详见 §4：`herdr` 不支持 `command`/`args`/`shell`；三端均忽略 `login`/`exit`；`hc`/`tmux` 现已支持 `command`+`args` 合并与 `size`） |
| 29 | `session.destroy` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可完整实现（herdr 补 1 行）/ P1 | 销毁会话及全部终端并抑制 `child_exited`（三者均忽略 `undoable`）。**隐蔽缺陷**：`herdr` (`ops.go:258`) 漏调 `b.track.Destroying(sid)`，关闭瞬间可能误发 `child_exited` |
| 30 | `session.set_label` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | `herdr` 调 `workspace.rename`；`hc` 并发更新终端 `rex.session_label` + `customLabels` 写 `doc`；`tmux` 同步 `rename-session` 与 `@rex_session_label` |
| 31 | `session.move` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 三后端均已持久化排序：`herdr` 原生调 `workspace.move`；`hc` 写入 `layoutDoc.WantSessOrd`（`want_sess_ord`）经 `scheduleDocSave()` 持久化并在 `forgetClosed` 清理；`tmux` 经 `set-option -s @rex_session_order` 持久化，并在 `Ping` 中读取 `#{@rex_session_order}` 恢复（零额外 RTT） |
| 32 | `session.help` | — | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 校验会话存在后返回 `help.all` schema |
| 33 | `session.list_clients` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回已 attach 到该会话的客户端列表 |

---

### 2.5 Window（8 个）

| # | API | 特性 | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|---|
| 34 | `session.new_window` | Idempotent | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可部分增强 / P1-P2（见 §4） | 支持自定义标签与嵌套分屏回滚；Spawn Options 限制同 #28 |
| 35 | `session.close_window` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整（herdr 补校验）/ P2 | 关闭窗口及其全部 block（含浮动层），忽略 `undoable`。小瑕疵：`herdr` `tabOp` 未校验 `tab` 是否归属指定 `session_id` |
| 36 | `session.set_window_label` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | `herdr` 调 `tab.rename`；`hc` 并发更新 `rex.window_label`；`tmux` 调 `rename-window`（空串恢复 `automatic-rename`） |
| 37 | `session.focus_window` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 切换会话活动窗口并发 `active_window_changed`（`hc` 持久化 `active` 至 `doc`） |
| 38 | `session.focus_next_window` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 按窗口序前移，支持 `wrap` |
| 39 | `session.focus_previous_window` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 按窗口序后移，支持 `wrap` |
| 40 | `session.move_window` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 三后端均已持久化窗口排序：`herdr` 调 `tab.move`、`tmux` 调 `move-window`；`hc` 写入 `layoutDoc.WinOrd`（`win_ord`）经 `scheduleDocSave()` 持久化 |
| 41 | `session.transfer_window` | Since rev 22 | 各自后端 | ✅ | ❌ | 🟡 | ✅ | herdr:可部分增强 / P2；hc:跨机硬阻塞 / P2 | **tmux**：原生 `move-window` 连同浮动层窗口原子迁移。**hc**：同机重打标签迁出（`emptySess` 仅内存），**跨 machine 属 OS 物理限制不可迁移**。**herdr**：返 `not_supported`；虽可用 `layout.export` + 多次 `pane.move` 模拟，但存在三大硬伤：① 跨 workspace `pane.move` 会改变 `pane_id` 致 `block_id` 失效与 hub 断流；② 迁空源 workspace 会被 Herdr 自动关闭；③ 非原子难回滚 |

---

### 2.6 Block（14 个）

| # | API | 特性 | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|---|
| 42 | `block_creator.list` | — | `common` | ✅ | 🟡 | 🟡 | 🟡 | `fs`/`tunnel`/`onboarding` 架构不适用 / P3-WontFix | 原生 Rex 含 `terminal`/`viewer`/`fs`/`tunnel`/`onboarding`；三后端暴露 `com.superlogical.terminal`（`shell` flavor，声明 `ui:["terminal"]`、`drop:["file","directory","text/plain"]`）和 `com.superlogical.viewer`（`file` flavor，32 个方法、45 条 `api.keys`）。`--remote`、非 darwin/linux（Windows、BSD）以及 hc `--multi-host` 的远端机器实例下只有终端 |
| 43 | `session.new_split` | Idempotent | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | hc/tmux 可完整实现 / P1-P2；herdr 可部分增强 / P2 | **共同限制**：① 拒绝 `split:` 节点作为 `anchor_id`（报 `not_supported`）；② 拒绝拆分浮动块（单块浮层限制）。**难点**：`hc` 桥接层自有 BSP 树，最易落地 `split:` 与浮层树（P1）；`tmux` 根节点可用 `split-window -f`，任意内部节点需构造合法 checksum `select-layout` 串（P2）；`herdr` `pane.split` 仅接受 `pane_id`，改用 `layout.apply` 易引发重排闪烁 |
| 44 | `session.new_block` | Idempotent | 各自后端 | ✅ | ❌ | ❌ | ❌ | 上游阻塞 / P3-WontFix | 原生 Rex 可建不属任何窗口的游离 block；三后端均返 `not_supported`。强行用隐藏 tab/window 模拟会污染原生 Herdr/tmux UI 且破坏 `hc` 拓扑模型 |
| 45 | `block.close` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 支持 `keep_last`（409 conflict）、清 `Common` 状态；`hc` 关闭前 `pinWindowSiblings` 防窗口分裂；`tmux` 关闭最后平铺块自动 dock 首浮层保 `window_id`；三者忽略 `undoable` |
| 46 | `block.event` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 可部分增强 / **P1** | 转发 5 种输入事件，详见 §5.1（`herdr` 修饰功能键丢失与 `paste` 缺 bracketed paste、`tmux`/`hc` 缺 DECCKM/CSI u 与 `focus` 边界） |
| 47 | `block.method` | — | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 统一分发 22 个 `com.superlogical.terminal.*` 方法（兼容带/不带前缀及顶层直调）；在 viewer block 上分发 viewer 的 32 个方法与 15 个共用终端方法（`title`、`write`、`size` 等） |
| 48 | `session.set_block_label` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | `herdr` 调 `pane.rename`；`hc` 写 `rex.label`；`tmux` 写 `@rex_label` |
| 49 | `session.describe_block` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回 `placement:"placed"`、`window_id`、label、owner、creator/flavor、`host_id`、`layer_id`（取自 `session.view`）、`ui:["terminal"]` 与终端 API 描述 |
| 50 | `session.list_blocks` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 列出指定会话内全部已放置 block（无 detached block），每个带 `layer_id` 与 `ui:["terminal"]` |
| 51 | `session.detach_block` | — | 各自后端 | ✅ | ❌ | ❌ | ❌ | 上游阻塞 / P3-WontFix | 原生 Rex 可将 block 摘离为 detached 状态；三后端均返 `not_supported`，难点同 #44 |
| 52 | `session.move_block` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可完整实现（随浮层树）/ P2 | 支持同窗/跨窗移动及浮层停靠回平铺；共同限制为 `anchor_block_id` 不能是浮动块（单块浮层）。`herdr` 同 tab 移动借临时 tab 中转（原生 TUI 会微闪）；`hc` 靠 `markBornLocked` 防非原子标签切换并发错剪 |
| 53 | `session.swap_blocks` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 三后端均已支持同会话内的同窗/跨窗平铺↔平铺、平铺↔浮动与浮动↔浮动互换：`herdr` 在 `refreshMu -> mu` 下协调同 tab `pane.swap` 与跨 tab `pane.move`（兼容 1↔1 / 1↔N / 缩放 tab）并同步交换 `b.floats`/双层缩放；`hc` 替换布局树叶节点、交换浮动层与窗口标签并带错误回滚（跨机报 `409 conflict`）；`tmux` 用 `swap-pane` 跨窗并在 `transferMu` 下互换/清理 `@rex_float_*` 元数据与双层缩放态 |
| 54 | `session.zoom_block` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 完整实现 Rex 双层缩放（`tiled_zoomed_block_id` 与 `zoomed_block_id` 独立）；`hc` 写 `doc` 持久；`herdr` 浮层缩放与 `tmux` 单 pane/浮层缩放仅内存 |
| 55 | `session.resize_pane` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 调整相邻分屏比例；`herdr` 内置 500ms 自动重排防抖过滤 Rex.app 浮出/停靠瞬态 0.5 重置；`tmux` 换算整数行列调 `resize-pane` |

---

### 2.7 Layer / Floating（7 个）

> **共同限制与架构差异**：原生 Rex 的浮动层是完整布局树，可在浮层内继续分屏；目前三后端均约束 **「每浮层仅单 block」**。但演进潜力截然不同：**hc**（桥接层自有 `layoutDoc`）与 **tmux**（每浮层本就是独立 tmux window，只需把 `@rex_float_*` 从 pane 选项升格为 window 选项）均可**完整实现多 block 浮动层树**；而 **herdr** 无原生浮层与 KV 存储，仅能靠本地侧车文件补持久化，原生多块浮层属上游阻塞。

| # | API | Since / 特性 | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|---|
| 56 | `session.float_block` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | hc:P1 / tmux:P2 可完整实现；herdr:上游阻塞(P2 侧车持久) | **纠偏**：`hc`/`tmux` 禁止浮出窗口最后一个平铺 block，但 **`herdr`（`layers.go:349`）允许浮出所有平铺 block**（平铺 `layout` 退化为 `nil`）。`herdr` 仅内存记录（原生 TUI 仍平铺）；`hc` 写 `doc`；`tmux` `break-pane` 建独立 window 写 `@rex_float_*`（原生 tmux 可见额外 window） |
| 57 | `session.new_layer` | Idempotent | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | hc:P1 / tmux:P2；herdr:P1 补校验 | 三者均拒绝 `split` 布局。**缺陷**：`herdr` `hNewLayer`（`layers.go:453`）漏调 `checkLayout`，导致 `command`/`args`/`shell` 被静默忽略而非报 `not_supported`；且底层 split 新 pane 会挤压原生 Herdr 布局 |
| 58 | `session.close_layer` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 随 #57 升级 / P2 | 销毁浮层内单终端；升格多 block 浮层后需遍历 kill 子树（`tmux` 直接 `KillWindow`） |
| 59 | `session.resize_layer` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 已适配单块 / P2 | 更新归一化 `bounds`；`herdr` 仅内存、`hc` 写 `doc`、`tmux` 写 `@rex_float_bounds` |
| 60 | `session.raise_layer` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 同 #59 / P2 | 提升浮动层 Z 序（置顶或相对 `relative_layer_id`）；`tmux` 远端多浮层重排可合批减 RTT |
| 61 | `session.lower_layer` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 同 #59 / P2 | 降低浮动层 Z 序 |
| 62 | `session.set_layer_state` | Since rev 9 | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | tmux 补置顶 / **P1** | 切换 `minimized`/`normal` 并拒绝最小化最后可见 pane。**纠偏**：`tmux`（`ops.go:1519`）在 `normal + focus=true` 时仅清 `@rex_float_min` 聚焦、**未提升 `@rex_float_z` 置顶**，易被其他浮层遮挡 |

---

### 2.8 Focus（5 个）

| # | API | Since | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---:|---|---|---|---|---|---|---|
| 63 | `session.focus_block` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | tmux 补置顶 / **P1** | 聚焦指定 block 并激活所在窗口；`herdr`/`hc` 会自动取消最小化并置顶浮动层，**但 `tmux`（`ops.go:974`）取消最小化时未提升 `@rex_float_z` 置顶** |
| 64 | `session.focus_direction` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整（herdr 微修）/ P2 | 几何邻接切换焦点，支持 `wrap`。小边界：`herdr` 调原生 `pane.focus_direction` 在存在最小化浮层时可能误落到被最小化 pane（因 Herdr 树不感知浮层态） |
| 65 | `session.focus_next_pane` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 按可见 pane 顺序轮换（正确跳过最小化浮层与被 zoom 遮挡的平铺块），支持 `wrap` |
| 66 | `session.focus_previous_pane` | — | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 同 #65 反向步进 |
| 67 | `focus_history.reverse` | rev 19 | `common` + `server` | ✅ | ✅ | ✅ | ✅ | 已完整（hc/tmux 可优化）/ P2 | 完整实现按 client/principal 记录 256 条历史、多维过滤与游标回退；`hc`/`tmux` 暂未实现 `FocusPlacer` 快速路径（每次移动多建一次 View，可作 P2 性能优化） |

---

### 2.9 Ownership（2 个）

| # | API | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 68 | `session.own_block` | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 支持 `mode="take"` 与 `"request"` 排队、发 `block_owner_changed` 并应用 owner 期望尺寸（实际 PTY 生效受各后端 `terminal.resize` 边界约束） |
| 69 | `session.disown_block` | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 释放所有权并顺位交给队首仍 attach 的等待客户端；detach/断连自动交出 |

---

### 2.10 Client & Scripting（10 个）

| # | API | Since | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---:|---|---|---|---|---|---|---|
| 70 | `client.list` | — | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回已连接客户端列表（按连接时间排序，支持 `session_id`/`kinds` 过滤） |
| 71 | `client.set_label` | — | `pkg/rex/server` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 更新客户端标签并广播 `client_changed` |
| 72 | `client.key` | — | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | 按键编码可增强 / P1；Lua keymap / WontFix | 无服务端 Lua keymap（`handled` 恒为 `false`），直接将 `prefix` + `key` 编码写入终端；按键编码边界同 §5.1 `key` |
| 73 | `client.keymap` | — | `common` | ✅ | 🟡 | 🟡 | 🟡 | 架构不适用 / P3-WontFix | 保存客户端声明 actions，并返回各 creator（terminal 与 viewer）的 block actions 及默认 `keys`（preview.4／revision 69 起；更低 revision 不带 `keys`）；无 Lua 配置故 `bindings` 恒为空 |
| 74 | `client.action` | — | `common` | ✅ | 🟡 | 🟡 | 🟡 | 架构不适用 / P3-WontFix | 支持 `com.superlogical.terminal.*` 与 `com.superlogical.viewer.*` 块动作，经 creator 感知的 block 方法路由分发；动作的 creator 与目标 block 不符返 `not_found`；不支持服务端自定义 Lua 动作，传 `server` 返 `not_supported` |
| 75 | `client.perform` | — | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 向目标客户端派发动作（单客户端最多 16 并发排队、默认超时 10s/上限 30s、发 `client_perform_requested`/`client_performed`） |
| 76 | `client.reply` | — | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 客户端回传 `client.perform` 结果或错误（校验 `call_id` 归属） |
| 77 | `client.inspect` | — | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回目标客户端描述及通过 `client.keymap` 声明的动作列表 |
| 78 | `client.set_script` | — | `common` | ✅ | ❌ | ❌ | ❌ | 架构不适用 / P3-WontFix | 传入非空 `scripts` 返 `not_supported`（不内置 Lua 沙盒）；空列表返成功 |
| 79 | `client.undo_close` | rev 20 | `common` | ✅ | ⚠️ | ⚠️ | ⚠️ | 上游阻塞 / P3-WontFix | 恒返 `404 not_found ("nothing to undo")`。三底层复用器关闭即杀 PTY 无法复活进程；强行隐藏延迟销毁会污染原生 UI 并造成后台进程泄漏 |

---

### 2.11 Target（2 个）

| # | API | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 80 | `target.resolve` | `backend` + 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 统一基于 `backend.Model` 实现 ID/label/序号/短 hex 后缀解析及原生 Rex 风格消歧与错误文案 |
| 81 | `target.complete` | `backend` + 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 统一基于 `backend.Model` 按前缀补全 session / window / block / client |

---

### 2.12 Data Plane（1 个）

| # | API | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 82 | `data.connect` | `pkg/rex/server` + 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | `RESUME` 已完整；真快照属上游阻塞 / — | 60s 一次性 ticket，承载 `rex.data.terminal.v1` 与 `rex.data.bytes.v1`。`pkg/rex/server` 共享层已完整实现 `rex.data.terminal.v1` 的 `RESUME` 断流续传（2 MiB 环形缓冲 + 60s 宽限窗 + token 轮换）；仍为 🟡 是因为三后端首屏均以静态 80×24 `BlankSnapshot` 打底再接历史回放/重绘，无原生 Ghostty 二进制快照（详见 §6.1） |

---

## 3. Terminal Block API 完整清单（全部 20 个）

所有终端块方法均既可通过 `block.method`（带或不带 `com.superlogical.terminal.` 前缀）调用，也可作为顶层 RPC 方法 `com.superlogical.terminal.<name>` 直接调用。

| # | Method（`com.superlogical.terminal.*`） | 实现层 | Rex | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---:|---|---|---|---|---|---|---|---|
| 1 | `write` | 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整（小边界）/ P3 | 写终端输入返 `bytes_written`，单段 `ESC[200~...ESC[201~` 按 DECSET 2004 智能处理。**细节点**：`herdr` 无 controlling hub 时剥离标记明文发；`hc` 冷启动 hub 可能漏判附着前 2004 态；`tmux` `>=256B` 走 `paste-buffer` 仅限活跃 control hub 且不含 NUL（否则走 `send-keys -H`） |
| 2 | `resize` | `common` + 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | hc 可完整实现 / **P1**；herdr/tmux 属上游约束 | 均经 `Common` 按 owner 仲裁。**herdr**：仅 controlling hub 生效，外部 Herdr 客户端占用时静默退为观察模式（且外部释放后不自动升回）；**hc（纠偏）**：`size.go:65` 仅在活跃 `termHub` 存在时才发 `KindResize`，无 hub 时仅缓存在内存却提前发 `size_changed`（可按需 `ensureHub` 解决）；**tmux**：窗口级共享尺寸 + 20–60ms 合并 + 250ms `watchClients` 原生客户端争用仲裁 |
| 3 | `size` | `common` + 各自后端 | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 返回当前行列、像素单元尺寸、owner 及所有客户端 `desired` 列表；`tmux` 查询前会先 `flushResize` |
| 4 | `format` | 各自后端 + `common.Page` | ✅ | 🟡 | 🟡 | 🟡 | 其余属上游边界 / — | 支持 `text`/`vt`/`html`、`trim`、`max_bytes`（超长存 blob 分页）。**共同限制**：① 固定 1000 行上限；② **均忽略全部 12 个 `extra_*` VT 状态标志**；③ **`unwrap`**：`herdr` 与 **`tmux`（原生 `capture-pane -J`，保留 `trim`）**均已支持，`hc` 受 `terminal.read` 协议限制无法反推软折行 |
| 5 | `clear` | 各自后端 | ✅ | ✅ | 🟡 | 🟡 | hc/tmux 可见网格属上游边界 / P2 | **herdr**：调原生 `pane.clear` 并清桥接历史；**hc**：仅向已连 Rex viewer 发 `\x1b[2J\x1b[3J\x1b[H]`，不清服务端历史（重连复现）；**tmux**：已补 `alternate_on` 保护（全屏 TUI 运行时 no-op 防误清/失步），但正常屏 `clear-history` 仅清回滚历史并向已连 viewer 发清屏序列，不清 tmux 自身可见网格 |
| 6 | `reset` | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | tmux/herdr 可部分增强 / P2；hc 属上游阻塞 | **herdr**：退化调 `pane.clear`（可补向 viewer 发 RIS）；**hc**：仅向已连 viewer 发 RIS `\x1bc`（不清上游 VT 状态）；**tmux**：仅向 viewer 发 RIS（可补原生 `send-keys -R` + `clear-history` 重置 tmux 仿真器并清 `program_status`） |
| 7 | `title` | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可微补 `owner` / P2-P3 | 读取终端标题（`herdr` `terminal_title` / `hc` `Title` / `tmux` `pane_title`）；**共同小遗漏**：三后端均未填可选字段 `owner`（可近似填当前前台进程，与 `title_changed` 对齐） |
| 8 | `pwd` | 各自后端 | ✅ | ✅ | ✅ | ✅ | 可微补 `owner` / P2-P3 | 格式化为 `file://<host><path>`；同 #7 均未填可选 `owner` 字段 |
| 9 | `process` | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | herdr/tmux 本机精修 / P2；远端属上游边界 | 返回 `home`/`child`/`foreground`/`ancestors`/`last_exit`。**差异与剩余限制**：① 本机补 `path`/`invoked_path`/`ancestors`（无祖先 `cwd`），远端省略；② **herdr**：`last_exit` 恒空，本机 UID 假定为桥接用户（`sudo` 错）；③ **hc**：已修复根进程名（`rootProcessName`）、本机 `child` `Procs.Fill` 与 `LastExit`（支持 `Error`/纯信号/`Reason`），仍因远端机器无 `uid`/`user`/`home`/`exe`/`ancestors` 保持 🟡；④ **tmux（死代码与偏差）**：`topology.go:200` 过滤所有 `Dead` pane 导致 `DeadStatus`/`LastExit` **永不可达**，`child.Name` 误填 `CurrentCommand`，`foreground.User` 覆写为桥接用户，远端 `uid` 硬编码 `0` |
| 10 | `ports` | `common` | ✅ | ⚠️ | ⚠️ | ⚠️ | 本机/SSH 可部分增强 / P2 | 固定返 `{status:"unsupported", ports:[], processes:[]}`。**可行性**：三端均有 shell PID（`pane.process_info.shell_pid` / `term.PID` / `pane_pid`），本机可用 macOS `libproc` / Linux `/proc` 枚举子进程树监听 TCP 端口（跨用户降级 `partial`），远端可按需 `ss`/`lsof`；难点在于跨平台 syscall 与 `ports_changed` 轮询开销 |
| 11 | `modes` | 各自后端 | ✅ | ❌ | ❌ | ❌ | tmux 可部分增强 / P2；herdr/hc 属上游阻塞 | 三后端均返 `not_supported`。`tmux` 3.2+ 原生暴露 12 个核心 mode format 变量（`alternate_on`/`bracket_paste_flag`/`mouse_*`/`keypad_cursor_flag` 等）可实现高可用子集；`herdr`（重绘帧）与 `hc`（无 VT 快照且冷启动盲区）需上游暴露 |
| 12 | `input_mode` | 各自后端 | ✅ | ❌ | ❌ | ❌ | herdr(本机)/tmux 可完整实现 / **P1**；hc 属上游阻塞 / P2 | **重大概念纠偏**：Rex schema 定义 `input_mode` 为 **POSIX PTY termios `{echo, canonical, signals}`**（用于密码输入无回显检测），**并非 Kitty keyboard**！`herdr` `pane.process_info` 与 `tmux` 已暴露 `pane_tty`，本机可直接 `O_RDONLY\|O_NOCTTY\|O_NONBLOCK` + `tcgetattr`（`tmux` 远端可 `stty`）轻松实现；`hc` 未暴露 slave tty 路径需上游支持 |
| 13 | `program_status` | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | tmux 可完整实现 / **P1**；hc 可部分增强 / P2；herdr 属上游阻塞 | **纠偏（hc/tmux 原误标 ✅）**：**herdr** 仅映射内置 agent 状态（非通用 OSC 7501）；**hc** 原生仅支持单条根记录（`id=""`，缺 64 条层级子记录、`progress`、`title`）；**tmux** 仅在有活跃 Rex viewer 挂 `paneMonitor` 时才从 `%output` 解析 OSC 7501，且丢弃子 `id`/`progress`、不回 `?` 查询、无前台/重置自动清理 |
| 14 | `program_resume_records` | `common` | ✅ | ⚠️ | ⚠️ | ⚠️ | 上游阻塞或架构不适用 / P3-WontFix | 固定返空 `{records: []}`。依赖 OSC 7577 与 `init.lua` 信任规则及服务端重启编排；底层复用器自身长驻管理终端生命周期，无需桥接重放 |
| 15 | `set_theme` | 各自后端 | ✅ | 🟡 | 🟡 | 🟡 | owner 仲裁可完整实现 / **P1**；改原生配色属上游边界 | 仅下发给已连 Rex viewer（**不会改变**原生客户端配色；`hc` 另经 `KindFacts` 转发 `fg`/`bg`/`cursor` 给 OSC 10/11/12）。**共同缺陷**：三后端均未按 schema 做 block owner 仲裁，非 owner 客户端可直接覆盖主题 |
| 16 | `list_dir` | `common` + `FileSource` | ✅ | ✅ | 🟡 | ✅ | hc 可部分增强 / P2 | 支持相对 `pwd`/`~`/绝对路径、`prefix`/`limit`/`files`；`herdr`/`tmux` 本机直读、`--remote` 走 SSH；`hc` 远端机经 `machine.exec` 跑 shell 脚本受 8 MiB stdout 上限约束（可改为远端先按 `prefix` 过滤） |
| 17 | `download_begin` | `common` + `FileSource` | ✅ | ✅ | 🟡 | ✅ | hc 可部分增强 / **P1** | 签发 `rex.data.bytes.v1` 一次性票据，支持 ETag `if_none_match`；`hc` 远端机走 `machine.exec` 限 **8 MiB**（可用分片 `dd` 流式读取突破，根治需上游流式 RPC） |
| 18 | `upload_begin` | `common` + `FileSource` | ✅ | ✅ | 🟡 | ✅ | hc 可部分增强 / **P1** | 批量上传（≤64 文件、单文件/全服 256 MiB），落盘后 bracketed paste 注入路径；`hc` 远端机走 `terminal.put` 限 **8 MiB**（可对接上游 `put_chunks` 或 `machine.exec` 分片写入突破） |
| 19 | `blob_read` | `common` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 分页读取 `format` 超长输出与大选区（5 分钟 TTL、全服 16 MiB、单次 ≤960 KiB，UTF-8 安全切片） |
| 20 | `clipboard_read` | `common` | ✅ | 🟡 | ✅ | ✅ | herdr:上游阻塞；tmux/hc:受监控范围影响 / **P1** | 分页读取剪贴板池（2 分钟 TTL、全服 4 MiB）。**重大纠偏**：`herdr` 虽接通 `blobs`，但因 Herdr 0.9.5 **从不向 direct terminal 推送 `term.Clipboard`**，实际池恒空必返 404！`hc`/`tmux` 在活跃 hub/viewer 下正常可用（无 viewer 时漏捕获） |

### 3.1 Rex 1.1.0-preview.2 新增

| 项目 | Rex（原生） | herdr | hc | tmux | 说明 |
|---|---|---|---|---|---|
| `terminal.input` | ✅ | 🟡 | 🟡 | 🟡 | `common` 把 `text`、`paste`、`key` 依次交给各后端的 `write`：相邻的 text 和 key 合成一次写入，每个 paste 单独作为 bracketed paste 写入，由 `write` 按 DECSET 2004 处理。所有 part 先校验再发送。与原生的差别：按键按 legacy xterm 编码，不跟随程序的键盘协议；paste 与前后文本分几次写入，Herdrex 自己的调用不会互相插入，但其他原生客户端的输入可能插入其间。`rex send --submit` 用它 |
| `terminal.drop` | ✅ | ✅ | ✅ | ✅ | `common` 实现，按原生 preview.4 实测对齐：`text/plain` 合成一次 bracketed paste（`\n`→`\r`，其他 C0 和 DEL 换空格），合计超过 2 MiB 拒绝；本机路径按原生规则转义后粘贴；不在本机的文件经 `drop:` 数据流（单文件 tar）收下再粘贴副本路径。与原生的差别：不在本机的**文件夹**返 `refused`（原生会发 ref 拷过去） |
| `block_created` / `block_closed` 字段 | ✅ | ✅ | ✅ | ✅ | 带 `creator_name`、`flavor`、`label`；`block_created` 带 `ui:["terminal"]`；`block_closed` 带 `reason`：程序退出为 `exit`，会话结束为 `session`，`block.close`、`session.close_window`、窗口经 `session.transfer_window` 移走为 `request` |
| `availability`、`drag`、`host` | ✅ | — | — | — | Herdrex block 始终可用、不可拖出、跑在本 host，按 schema 省略 |
| 按 revision 隐藏新字段 | ✅ | ❌ | ❌ | ❌ | 原生对 revision 31 的连接不发 `ui`、`layer_id` 与新事件字段；Herdrex 对所有 revision 都发。都是可选字段，Rex 1.0.1 客户端的 e2e 照常通过 |

### 3.2 Rex 1.1.0-preview.4 新增

| 项目 | Rex（原生） | herdr | hc | tmux | 说明 |
|---|---|---|---|---|---|
| viewer 的 30 个按键方法 | ✅ | ✅ | ✅ | ✅ | viewer creator 从 2 个方法增至 32 个（`open`、`drop` + 30 个按键方法），`api.keys` 45 条；`session.describe_block` 列出 47 个方法（32 个 viewer 方法 + 15 个共用终端方法）和 45 条 `api.keys`。行为见 [rex-viewer.md](ref/rex-viewer.md) |
| `keys` 与 `action` 元数据 | ✅ | ✅ | ✅ | ✅ | 只在连接协商到 revision 69 时下发：`common.APIForRevision` 与 `ClientInspect` 按调用方 revision 裁掉 `keys` 与 `action`，`block_creator.list`、`session.describe_block`、`client.keymap`、`client.inspect` 都如此。详见 [rex-1.1-preview4.md](ref/rex-1.1-preview4.md) |

---

## 4. 终端创建参数（Spawn Options，11 个字段）

作用于 `session.create`、`session.new_window`、`session.new_split`、`session.new_layer` 的 `layout.block.options`：

| Option 字段 | Rex（原生） | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---|---|---|---|---|---|---|
| `cwd` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 均支持普通路径与 `file://` URL；`hc` 在远端 `spawn_failed` 时自动退回默认目录重试 |
| `env` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | **纠偏**：**三个后端均同时支持 `{K: V}` 对象与 `["K=V"]` 列表**（`herdr` `ops.go:363` 同样兼容数组）。桥接新建非 viewer 终端时还会自动注入 `REX_SERVER`、`REX_SESSION`、`REX_BLOCK`（调用方显式设置的键优先，`TERM_PROGRAM` 不写）；`REX_SESSION` / `REX_BLOCK` 是预分配并持久化在各后端（Herdr metadata token、hc 终端标签、tmux 用户选项）的 Rex ID，用法见 [USAGE.md](USAGE.md) 第 7.3 节 |
| `path_prepend` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 自动拼接到 `PATH` 头部；`hc`/`tmux`/`herdr` 远端模式均自动探测或回退 POSIX PATH |
| `initial_input` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | 创建后写入初始输入，依赖内核 PTY 行规程承接 shell 启动前的早期字节 |
| `theme` | ✅ | 🟡 | 🟡 | 🟡 | 随 `set_theme` 补 owner / P2 | 仅对 Rex viewer 数据流生效（`hc` 另传 fg/bg/cursor），不改底层复用器自身配色 |
| `size` | ✅ | ✅ | ✅ | ✅ | 已完整 / — | `herdr`（`WantSize`）、`hc`（`RunParams.Size` + `WantSize`）与 `tmux`（单块首窗 `NewSession -x/-y` + `fillLayout` `WantSize` 覆盖 `create`/`new_window`/`new_split`/`new_layer`）均已支持 |
| `command` | ✅ | ❌ | ✅ | ✅ | herdr 补 `new_layer` 校验 / P1；探索 `layout.apply` / P2 | **`herdr`**：`create`/`new_window`/`new_split` 返 `not_supported`，**但 `new_layer` 漏校验被静默忽略（P1 修复）**；Herdr 0.9.5 仅 `layout.apply` 节点有 `command` 字段待验证。**`hc`/`tmux`**：支持字符串或 argv，并与 `args` 正确合并 |
| `args` | ✅ | ❌ | ✅ | ✅ | hc/tmux 已完整；herdr 同上 | **`hc`/`tmux`**：均支持字符串/数组 `command` + `args` 以及 `shell` + `args` 合并为 `argv`（仅当 `command` 与 `shell` 均省略时，单独传 `args` 仍走默认 shell）；**`herdr`**：同 `command` |
| `shell` | ✅ | ❌ | ✅ | ✅ | herdr 补 `new_layer` 校验 / P1 | `herdr` 返 `not_supported`（`new_layer` 漏校验）；`hc`/`tmux` 在 `command` 为空时生效（`shell: "none"` 配合 `command` 语义可微调） |
| `login` | ✅ | ⚠️ | ⚠️ | ⚠️ | hc/tmux 可部分增强 / P2-P3；herdr 属上游阻塞 | 三后端均忽略。`hc`/`tmux` 在显式 `shell` 时可传 `-l` 近似，但跨 OS/shell（fish/dash 等）及默认 shell 探测易脆弱 |
| `exit` | ✅ | ⚠️ | ⚠️ | ⚠️ | hc/tmux 可部分增强（`hold`）/ P2；herdr 属上游阻塞 | 三后端均忽略。`hc` `RunParams.Keep` 与 `tmux` `remain-on-exit on` 均可支持 `exit: "hold"`，难点在于改造拓扑过滤保留 dead block 及其只读数据流；`herdr` 无 dead pane 概念 |

---

## 5. Block 事件能力差异

### 5.1 输入事件（`block.event`，5 种）

| Event Type | Rex（原生） | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---|---|---|---|---|---|---|
| `key` | ✅ | 🟡 | ✅ | ✅ | 三端可部分增强 / **P1** | **纠偏（herdr 原误标 ✅）**：`herdr`（`keys.go:31-79`）静默丢弃 `super`、`release` 及 `ctrl`/`alt` + `delete`/`home`/`end`/`page_up`/`page_down`/`insert`，且丢弃了 `term.Conn` 已推送的 `*term.KeyboardProtocol`（可消费并在 controlling hub 直走 `h.conn.Input`）。**`hc`/`tmux`**：走 `termcodec` 标准 xterm 序列，**缺 DECCKM（应用方向键）、`Shift+Enter`/`Ctrl+Enter` 退化为 `\r` 且缺 Kitty keyboard（CSI u）**（`tmux` 可借 `keypad_cursor_flag` + 流追踪增强） |
| `paste` | ✅ | 🟡 | ✅ | ✅ | herdr 可部分增强 / **P1** | **`herdr`**：`block.event(paste)` 直接走 `pane.send_text` 不包 bracketed paste，可低成本复用 `TerminalWrite` 已有的 `b.pasteInput` 在 controlling hub 下按 DECSET 2004 智能包裹。**`hc`**：按流追踪 2004 决定包裹（存在冷启动盲区）。**`tmux`**：经 `paste-buffer` 由 tmux 原生处理（过滤 NUL） |
| `mouse` | ✅ | 🟡 | 🟡 | 🟡 | tmux/hc 补 UTF-8 / P3；选区 / WontFix | **纠偏**：`hc`/`tmux` 使用 `termcodec/mouse.go` **仅支持 X10 与 SGR 1006，不支持 UTF-8（DECSET 1005）**；未开启鼠标模式时不在服务端合成选区（由 Rex.app 前端处理，无需后端模拟）。**`herdr`**：仅 controlling hub + MouseCapture 下透传 3 键及滚轮 4–7（不支持像素坐标），非捕获态左键拖拽后端合成选区并发 `selection_copied` |
| `wheel` | ✅ | ✅ | 🟡 | 🟡 | hc/tmux / P3-WontFix | **`herdr`**：鼠标捕获态发滚轮事件，否则累计偏移调 `pane.scroll` 翻回滚；**`hc`/`tmux`**：仅鼠标捕获态编码发送，未开启时由 Rex.app 前端本地滚屏（强驱 tmux copy-mode 会污染原生客户端） |
| `focus` | ✅ | ⚠️ | 🟡 | ⚠️ | hc 修覆写 / P2；tmux 流追踪 / **P1**；herdr 上游阻塞 | **纠偏（hc 原误标 ✅）**：**`hc`** 调 `KindFocus`，但无活跃 hub 时静默丢弃，且 `hub.go:349` 在 `applySize` 时无条件发 `Focus(true)` 覆盖失焦态。**`tmux`** 静默忽略，可在 `paneMonitor` 追踪 DECSET 1004 补发 `\x1b[I`/`\x1b[O]`（无 `focus_events_flag` 故存在 attach 前盲区）。**`herdr`** `term.Conn` 无 Focus 原语，盲写 `\x1b[I` 会在普通 shell 打乱码，需上游支持 |

### 5.2 输出事件（Terminal Block Events，11 种）

> **口径附注**：`docs/ref/rex-methods.md` 中另提及 4 种事件（`ports_changed`、`program_resume_changed`、`progress_report`、`url_clicked`），未包含在 API rev 31 `terminal_creator.json` 中，三个后端均未暴露。

| Event Type | Rex（原生） | herdr | hc | tmux | 可行性 / 优先级 | 差异说明与核心难点 |
|---|---|---|---|---|---|---|
| `title_changed` | ✅ | ✅ | ✅ | ✅ | 已完整（tmux 可降延迟）/ P2 | 经 `Tracker` diff 发出，`owner` 近似为前台进程；`tmux` 标题变更目前依赖 5s Poll / 拓扑事件（解析 OSC 0/2 可降到毫秒级） |
| `pwd_changed` | ✅ | ✅ | ✅ | ✅ | 已完整（tmux 可降延迟）/ P2 | 同上；`tmux` 解析 OSC 7 可实现即时更新 |
| `process_changed` | ✅ | 🟡 | 🟡 | 🟡 | 可部分增强 / P2 | 含递增 `generation`；本机补齐 `path`/`invoked_path`/`ancestors`（无祖先 `cwd`），远端省略；`herdr`/`tmux` 均有 1s 轮询延迟与 UID/User 偏差 |
| `size_changed` | ✅ | ✅ | ✅ | ✅ | hc/herdr 可微修 / P1-P2 | `herdr`/`hc` 由 `Common`/hub 发出（`herdr` 观察态外部变尺寸不发控制面事件；`hc` 无 hub 时提前发射）；`tmux` 由 `Tracker` 从实际 pane 尺寸发出 |
| `child_exited` | ✅ | 🟡 | ✅ | 🟡 | tmux 配合 `exit:hold` / P2；herdr 上游阻塞 | **`hc`**：查询并上报真实退出码与信号；**`herdr`**：Herdr `pane_exited` 不带退出码，恒报 `0`；**`tmux`**：默认 `remain-on-exit off` 销毁即丢退出码，恒报 `0`（不可擅改全局选项以免留僵尸 pane） |
| `clipboard_written` | ✅ | ⚠️ | ✅ | ✅ | herdr:上游阻塞；tmux:后台监控 / **P1** | **重大纠偏（herdr 原误标 ✅）**：`herdr` **未使用 `OSC52Parser`**，仅监听 `*term.Clipboard`，但 Herdr 0.9.5 仅发给 foreground shell 客户端，`term.Conn` **永不触发**！`hc`/`tmux` 经 `OSC52Parser` 有效，但依赖活跃 `termHub`/`paneMonitor`（无 viewer 时漏捕获） |
| `program_status_changed` | ✅ | 🟡 | 🟡 | 🟡 | tmux 可完整实现 / **P1**；hc 可部分增强 / P2；herdr 上游阻塞 | **纠偏（hc/tmux 原误标 ✅）**：`herdr` 仅映射内置 agent 状态（新 block 初始不附带）；`hc` 仅单根记录无 `progress`/`title`；`tmux` 依赖活跃 viewer 且仅单根记录（解耦后台监控并扩充解析器即可补齐） |
| `program_status_removed` | ✅ | 🟡 | 🟡 | 🟡 | tmux 可完整实现 / **P1**；hc 可部分增强 / P3 | **纠偏（tmux 原误标 ✅）**：`herdr`/`hc` 仅发 `reason="foreground"`；`tmux` 仅在收到清除序列时发 `reason="clear"`，缺乏前台进程退出/切换自动清理（易导致 Ctrl+C 打断 Agent 后卡在 `working`） |
| `desktop_notification` | ✅ | 🟡 | 🟡 | 🟡 | hc/tmux 可部分增强 / **P1**；herdr 上游阻塞 | 三后端目前**仅**在 `--notify` 且 `program_status` 进入 `blocked`/`done` 时合成，**不解析 OSC 9/777**。`hc`/`tmux` 可在输出流新增 OSC 9/777 解析器（需排除 `OSC 9;4` 进度条并防重复通知）；`herdr` 为重绘帧需上游支持 |
| `bell` | ✅ | ⚠️ | ❌ | ❌ | hc/tmux 可部分增强 / **P1**；herdr 上游阻塞 | **重大纠偏（herdr 原误标 ✅）**：`herdr` 虽写有 `*term.Bell` 转发，但 Herdr 0.9.5 仅向 foreground shell 推 `Bell`，direct terminal **实际收不到**！`hc`/`tmux` 可在输出流用 VT 状态机识别 Ground 态裸 `0x07`（必须排除 OSC 终结符 `0x07`）低成本实现 |
| `selection_copied` | ✅ | ✅ | ❌ | ❌ | hc/tmux / P3-WontFix | 仅 `herdr` 在非鼠标捕获左键拖拽后调 `pane.selection.read` 发射；`hc`/`tmux` 由 Rex.app 前端本地选区，无需后端重造 VT 网格或驱动 tmux copy-mode |

---

## 6. Data Plane 与系统级能力差异

### 6.1 Data Plane 专项对比

| 维度 | herdr | hc | tmux | 可行性 / 优先级 | 核心技术难点 |
|---|---|---|---|---|---|
| **票据与双子协议** | ✅ 60s 一次性 ticket，`terminal.v1`/`bytes.v1` | ✅ 同左 | ✅ 同左 | 已完整 / — | 无 |
| **断流续传（`RESUME`）** | ✅ 2 MiB 环形缓冲 + 60s 宽限窗 | ✅ 同左 | ✅ 同左 | 已完整 / — | 由 `pkg/rex/server` 共享层统一实现（`resume.go`/`data.go`）：每条 `rex.data.terminal.v1` 流维护 2 MiB 懒增长环形缓冲与 60s 断连宽限窗（`rex.data.bytes.v1` 保持一次性），在 `WELCOME` 前预注册防竞态，保持 `nonce` 并每次 `RESUME` 轮换 16 字节 token，校验 principal 与绝对字节偏移（超窗口返 `RejectUnavailable`、超前返 `RejectMalformed`），支持替换僵死连接及正常关闭/后端关闭/`session.detach`/超时自动回收 |
| **首屏快照与回滚** | 🟡 **纠偏**：同样先发静态 `BlankSnapshot`，再关 autowrap (`\x1b[?7l`) + 异步 `pane.read` ≤1000 行拼 `historyPush` + `term.Frame` | 🟡 静态 `BlankSnapshot` + 独立 `hc` 观察流（`Observe:true, History:1000`）重放 | 🟡 静态 `BlankSnapshot` + `SubscribeAndCapture` 原子捕获主/备/历史屏 + `%output` 严格保序衔接 | tmux 减重捕延迟 / **P1**；真快照属上游阻塞 | **tmux 性能缺陷**：首个 viewer 打开 pane 时 `attachMonitor` 与 `streamTerminal` 各调一次 `SubscribeAndCapture`，导致 2 轮捕获 + 最多 4 次 `show-buffer` SSH 子进程（复用首次捕获可砍半远端建流延迟）；三端均无法伪造原生 Ghostty 二进制快照 |
| **多客户端与控权/流控** | 🟡 单 pane 共享 1 hub 扇出；外部 Herdr 占用时退 `Observe` 且不自动回升 | ✅ 1 控制流（30s 空闲回收）+ 每 viewer 独立观察流隔离；`noticeCh` 满会非阻塞丢弃 | ✅ 共享 `sessionHub` + `paneMonitor` 扇出；`viewerQueue=4096` 慢消费者断流自保；自动处理 `%pause` | tmux 后台监控解耦 / **P1**；herdr 属上游阻塞 | `herdr` 单 controlling 限制无法在不踢掉原生客户端的前提下强抢控权；`tmux` 解除“无 viewer 不监控 `%output`”时需配合 `pause-after` 防高吞吐刷屏堵死 SSH 隧道 |

### 6.2 其他系统级能力差异

| 能力维度 | Rex（原生） | herdr | hc | tmux |
|---|---|---|---|---|
| **非终端 Block 类型** | ✅ `viewer`、`fs`、`tunnel`、`onboarding` | 🟡 `viewer`（经 `layout.apply` 启动，靠 pane token 识别） | 🟡 `viewer`（hc 终端加 label） | 🟡 `viewer`（靠 `pane_start_command` 识别） |
| **服务端 Lua 插件（`init.lua`）** | ✅ 完整支持键位/动作/钩子/`rex.exec` | ❌ 桥接端不运行 Lua（桌面 Rex.app 可通过本机 Rex Server 的 `init.lua` 控制远端 Herdrex） | ❌ 同 herdr | ❌ 同 herdr |
| **客户端脚本（`client.set_script`）** | ✅ 支持 | ❌ 不支持 | ❌ 不支持 | ❌ 不支持 |
| **数据流断流续传（`RESUME`）** | ✅ 支持 | ✅ 支持（`pkg/rex/server` 共享 2 MiB / 60s 环形缓冲） | ✅ 同 herdr | ✅ 同 herdr |
| **首屏数据流快照** | ✅ Ghostty 原生终端状态快照 | 🟡 静态 `BlankSnapshot` + `pane.read` ≤1000 行回滚 + 全帧重绘 | 🟡 静态 `BlankSnapshot` + 独立 `hc` 观察流历史回放 | 🟡 静态 `BlankSnapshot` + `capture-pane` 历史/主备屏 + `%output` 保序衔接 |
| **身份认证与访问控制** | ✅ 设备配对 + Tailscale 身份认证 | 🟡 无设备配对；靠网络边界控制（默认 `127.0.0.1`、`--lan` + `--allow`/`--allow-for`、Unix `0600`、防 DNS rebinding）。`--ts` 通过宿主机 `tailscaled` LocalAPI 识别 Tailscale 连接，默认只认本机 Tailscale 用户（`tailscale_owner`），`--tailnet-allow-identified` 放开；只有找不到 tailscaled socket 时才回退匿名放行，socket 存在但答不上来、主机未登录或被 tag 时拒绝启动（后两者可用 `--tailnet-allow-identified`） | 🟡 同 herdr | 🟡 同 herdr |
| **关闭撤销 / 端口发现 / 恢复记录** | ✅ 均支持 | ❌ / ⚠️ / ⚠️ | ❌ / ⚠️ / ⚠️ | ❌ / ⚠️ / ⚠️ |

> **关于 Lua 插件的实际表现**：使用 macOS/Windows 上的 **Rex.app** 连接 Herdrex 时，Rex.app 仍加载**本机 Rex Server** 的 `init.lua`（含 `herdrex rex install` 安装的插件）并通过 API 控制远端 Herdrex；但在 iOS 直连 Herdrex 或 `rex -S <herdrex> do <action>` 等无本机 Rex Server 场景下，Herdrex 不会执行任何服务端 Lua 逻辑。

---

## 7. 速查：三大后端之间的核心取舍

| 想做这件事 | herdr | hc | tmux |
|---|---|---|---|
| 创建窗格时指定自定义 `command`/`shell`/`args` | ❌ 不支持（`new_layer` 暂静默忽略） | ✅ 支持 | ✅ 支持 |
| 创建窗格时指定初始 `size` | ✅ 支持 | ✅ 支持 | ✅ 支持 |
| 跨 Session 迁移整个窗口（`transfer_window`） | ❌ 不支持 | 🟡 仅同机 | ✅ 支持 |
| 跨窗口或平铺↔浮动交换窗格（`swap_blocks`） | ✅ 支持 | ✅ 同机支持（跨机 409） | ✅ 支持 |
| `terminal.format` 的 `unwrap` 折行还原 | ✅ 支持 | ⚠️ 忽略（上游阻塞） | ✅ 支持（`capture-pane -J`） |
| 真实子进程退出码（`child_exited` / `last_exit`） | ❌ 恒为 0 / 空（上游阻塞） | ✅ 真实退出码与信号 | ❌ 恒为 0（`Dead` pane 被过滤，`DeadStatus` 实为死代码） |
| 通用 OSC 7501 程序状态上报 | ❌ 仅 Herdr 内置 agent 状态 | 🟡 原生单根记录（缺子 ID/`progress`） | 🟡 需活跃 viewer、仅单根（P1 可补齐） |
| 终端 `bell` 与剪贴板（OSC 52） | ⚠️ 0.9.5 direct terminal 未推送 | 🟡 仅活跃 hub 捕 OSC 52、无 `bell`（P1 可补） | 🟡 仅活跃 viewer 捕 OSC 52、无 `bell`（P1 可补） |
| 服务端鼠标 `selection_copied` 事件 | ✅ 支持 | ❌ 不支持（Rex.app 前端本地选区） | ❌ 不支持（Rex.app 前端本地选区） |
| 浮动层与排序跨 Herdrex 重启持久化 | ❌ 浮层仅内存（排序原生持久） | ✅ 布局/浮层与 session/window 排序均存 `doc`（仅空会话内存） | ✅ 布局/浮层与 session 排序均存 `@rex_*`（仅单 pane/浮层缩放内存） |
| 单桥接聚合多台远端机器 | ❌ 一桥接一目标 | ✅ 原生多机聚合 / `--multi-host` | ❌ 一桥接一目标 |
| 与原生复用器客户端共享窗口时的尺寸协同 | 🟡 外部控权时退为观察模式 | ✅ 多流并行，控制流直调 PTY（无 hub 延迟待修） | ✅ 250ms 焦点仲裁自动交还/接管窗口尺寸 |

---

## 8. 跨后端演进路线图与技术边界总览

### 8.1 P0 — 近期高 ROI 缺陷修复与必做补齐（全部已完成）

| 项目 | 状态 | 影响后端 | 涉及 API / 模块 | 核心改动与价值 |
|---|---|---|---|---|
| **1. `data.connect` `RESUME` 断流续传** | ✅ 已完成（`a7ddafe`、`e82f829`） | **三端共享** | `pkg/rex/server/resume.go`、`data.go` | 为每条活跃 `rex.data.terminal.v1` 流维护 2 MiB 有界环形缓冲与 60s 宽限窗、精确字节偏移校验与 token 轮换，消除移动网络/Tailscale/休眠唤醒的闪屏与全量重连 |
| **2. 修复 `session.swap_blocks` 跨窗与浮层互换** | ✅ 已完成（`2f3a31a`、`f29efe2`、`f026820`） | **herdr / hc / tmux** | `herdr/ops.go`、`hc/ops.go`、`tmux/ops.go` | `herdr` 在 `refreshMu -> mu` 下支持跨 tab 移动并同步交换 `b.floats`/双层缩放；`hc` 互换标签与 `windowState` 并带回滚；`tmux` 放开原生 `swap-pane` 跨窗并互换 `@rex_float_*` |
| **3. 补齐排序持久化（`session.move` / `move_window`）** | ✅ 已完成（`f29efe2`、`f026820`） | **hc / tmux** | `hc/layout.go`、`tmux/ops.go`、`pkg/tmux` | `hc` 在 `layoutDoc` 增加 `WantSessOrd`/`WinOrd` 并调 `scheduleDocSave()`；`tmux` 用 `set-option -s @rex_session_order` 持久化并在 `Ping` 零额外 RTT 恢复 |
| **4. 修复 Spawn Options `command`+`args` 与 `tmux` `size`** | ✅ 已完成（`f29efe2`、`f026820`） | **hc / tmux** | `hc/ops.go`、`tmux/spawn.go`、`tmux/ops.go` | 传 `command`+`args` 时合并为 `argv` 避免静默丢参；`tmux` 接通 `NewSession -x/-y` 与 `fillLayout` `WantSize` 支持初始 `size` |
| **5. `tmux` `terminal.format` 支持 `unwrap` & `clear` 保护** | ✅ 已完成（`f026820`） | **tmux** | `tmux/terminal.go`、`pkg/tmux` | `format` 对接原生 `capture-pane -J` 还原折行；`clear` 增加 `alternate_on` 检查防止误清 vim/Claude Code 画面 |
| **6. 修复 `hc` `terminal.process` 三处代码缺陷** | ✅ 已完成（`f29efe2`） | **hc** | `hc/terminal.go` | 修正 `child.Name` 改取根进程名（`rootProcessName`）、补本机 `child` 的 `Procs.Fill`、补齐 `LastExit` 的 `Error`/纯信号/`Reason` 支持 |

### 8.2 P1 — 显著提升 Rex.app / CLI 核心体验的高价值增强

| 项目 | 影响后端 | 核心改动与价值 |
|---|---|---|
| **1. `terminal.input_mode`（POSIX termios）** | **herdr (本机) / tmux** | 利用已采集的 `pane.process_info.tty` / `pane_tty` 调 `tcgetattr`（`tmux` 远端走 `stty`），让客户端感知密码输入无回显态（`echo=false`） |
| **2. 输出流 `bell` 与 OSC 9/777 `desktop_notification`** | **hc / tmux** | 在 `termcodec` 新增统一轻量 VT 状态机，准确区分 Ground 态裸 `0x07` 与 OSC 终结符、解析 OSC 9/777（排除 `9;4` 进度序列） |
| **3. `tmux` 后台 `paneMonitor` 解耦与消除首次重复捕获** | **tmux** | 对已 attach 会话维持轻量输出监控（配合 `pause-after` 防背压），修复后台窗口 OSC 7501/52/9/777/BEL 丢失；复用首 viewer 的 `SubscribeAndCapture` 砍半 SSH 建流延迟 |
| **4. 完整 OSC 7501（子 ID/`progress`/前台切换自动清除）** | **tmux**（`hc` P2） | 扩展 `pkg/programstatus` 支持层级子记录与进度，前台离开/`reset`/退出时发对应 `program_status_removed` 防状态卡死 |
| **5. 按键与粘贴体验修复** | **herdr / tmux** | `herdr`：`block.event(paste)` 复用 `b.pasteInput`；修复 `keys.go` 丢修饰功能键并消费 `*term.KeyboardProtocol` 直走 `term.Conn.Input`。`tmux`：补 DECCKM、`Shift+Enter` 及追踪 DECSET 1004 `focus` |
| **6. `hc` 解除 `split:` 锚点与多 block 浮动层限制** | **hc** | `hc` 自有 `layout.go` BSP/浮层树，低成本即可支持 `session.new_split` `split:` 锚点与浮动层分屏树 |
| **7. `hc` 远端大文件突破 8 MiB & 无 hub 时实时 `resize`** | **hc** | 远端下载/上传改用 `machine.exec` 分片或对接 `put_chunks`；`ApplyBlockSize` 按需 `ensureHub` 确保后台 PTY 尺寸立即生效 |
| **8. 语义一致性小修包** | **三端** | 三端 `terminal.set_theme` 补 owner 仲裁、`title`/`pwd` 近似补 `owner`；`herdr` `new_layer` 补 `checkLayout`、`hDestroy` 补 `Destroying(sid)`；`tmux` 浮窗聚焦/恢复同步置顶 `@rex_float_z` |

### 8.3 P2 — 中优先级能力扩展（有价值但非阻塞）

- **tmux 多 block 浮动层树 & `split:` 锚点**：将 `@rex_float_*` 从 pane 选项升格为 window 选项即可原生支持浮层内分屏（连带解除 `new_split`/`move_block`/7 个 Layer API 单块限制）；`split:` 根节点用 `split-window -f`，内部节点构造 `select-layout`。
- **本机 `terminal.ports` 监听端口发现（三端共享）**：基于 shell PID 子进程树结合 macOS `libproc` / Linux `/proc` 枚举监听 TCP 端口（`tmux`/`hc` 远端可按需 `ss`/`lsof`）。
- **`tmux` `terminal.modes`（12 原生 mode 子集）与 `terminal.reset`（`send-keys -R`）**：覆盖高频 DEC/ANSI 模式查询与真正复位 tmux 仿真器。
- **`hc` / `tmux` 支持 Spawn `exit: "hold"` 与真实死 pane 退出码**：分别对接 `hc` `RunParams.Keep` 与 `tmux` pane 级 `remain-on-exit on`，改造 `Resolve()` 保留显式 hold 的已退出终端。
- **`herdr` 进阶探索**：侧车文件持久化浮动层与缩放表；验证 `layout.apply` `command` 字段；`session.transfer_window` 经 `pane.move` 部分模拟（需权衡 `pane_id` 变更代价）；`focus_direction` 跳过最小化浮层。
- **其他细节优化**：`hc` 订阅 `events.subscribe(docs)` 热同步多端 `doc` 变更；`hc`/`tmux` 实现 `FocusPlacer` 降焦点历史开销；`hc` 修正 `focus` 在 `applySize` 时的误覆写；`tmux` `process` 字段精修与首屏快照补 `cursor_shape`/DECCKM。

### 8.4 底层协议硬边界（需上游改造或物理限制）

| 后端 | 硬边界与缺失的上游原语 |
|---|---|
| **herdr (0.9.5)** | ① Direct terminal (`term.Conn`) **不推送 `Bell`、`Clipboard`（OSC 52）、OSC 9/777、通用 OSC 7501/7577**（仅推给 foreground shell 客户端，且 `term.Frame` 为重绘帧无法旁路解析）；② `pane_exited` 无真实退出码；③ `workspace.create`/`tab.create`/`pane.split` 无 `command`/`args`/`shell`/`login`/`exit`；④ 单 pane 仅 1 个 controlling 客户端（与原生 Herdr 控权互斥且退为 Observe 后丢失 `MouseCapture`/`KeyboardProtocol`/resize）；⑤ 无原生浮动层、无持久化 KV、无单 pane `Focus` (DECSET 1004)、无 `pane.reset`/完整 `modes`、`pane.read` 硬限 1000 行；⑥ 跨 workspace `pane.move` 改变 `pane_id` 且自动关闭空 workspace |
| **hc (herdr-core)** | ① 无服务端 `terminal.clear` / `terminal.reset` RPC；② `terminal.read` 不暴露软折行标记（`unwrap`）与 `extra_*` VT 状态；③ 无完整 DEC/ANSI `modes` 快照、无 slave tty / termios (`input_mode`)、无 `MouseModes` 初始状态（`History:0` 冷启动盲区）；④ **跨 machine `session.transfer_window` 属 OS 物理限制**（活 PTY 无法跨内核迁移）；⑤ `events.subscribe` 不推 BEL/OSC 52/9/777，无活跃 `termHub` 时存在后台盲区；⑥ 远端 `Terminal`/`Foreground` 不携带 `uid`/`exe`/`ancestors` |
| **tmux (3.2+)** | ① 同窗所有 pane 强耦合于单一 window 尺寸且与原生 tmux 客户端争用（250ms 仲裁已近极限）；② pane 无法脱离 window 存在（`new_block`/`detach_block` 不可原生实现，浮动层在原生 tmux 仍可见为独立 window）；③ 默认 `remain-on-exit off` 下关闭即失退出码；④ 无完整 Ghostty 40+ mode 集、无 `focus_events_flag` / Kitty keyboard 栈查询接口（attach 前存在盲区）、无原生二进制快照；⑤ `capture-pane` 不可走 control mode（远端 SSH 必付独立 exec RTT） |

### 8.5 P3 / WontFix（与桥接定位冲突或无实际收益）

- **Platform 12 个 API**（`server.apple.*`、`server.pairing.*`、`server.tailscale.*`）：Herdrex 是跨平台轻量桥接，采用网络层白名单/Unix socket/`--ts` 控权，不复制 macOS App 沙盒、配对密钥体系或内嵌 `tsnet`；`--ts` 只用宿主机现成的 `tailscaled` 做身份识别，`server.pairing.admit` 校验对齐原生后返 `not_supported`。
- **Hosts 管理 3 个 API**（`hosts.list`/`put`/`remove`）：Herdrex 是被连接的远端 host，不嵌套托管二级 hosts 表。
- **服务端/客户端 Lua 脚本生态**（`server.config_reload` Lua 重载、`client.set_script`、`client.keymap` 服务端 bindings、`client.action` 跨服 Lua、`server.plugin_restart`）：不内嵌 Lua 运行时，桌面端复用本机 Rex Server 的 `init.lua`。
- **viewer 以外的非终端 Block Creator**（`fs`/`tunnel`/`onboarding`）：偏离终端复用器桥接定位。viewer 和 `session.open_items` 已在三后端实现。
- **`server.stop`**：安全边界（防止无认证远端 API 误杀宿主守护进程）。
- **游离块、撤销关闭与恢复记录**（`session.new_block`、`session.detach_block`、`client.undo_close`、`program_resume_records`）：与底层复用器生命周期模型冲突，假模拟会污染原生 UI 或造成僵尸进程。
- **hc/tmux 服务端选区与非鼠标模式滚屏**（`selection_copied`、非捕获态 `wheel`）：Rex.app 前端原生本地选区/回滚体验更优，无需后端重造 VT 网格或破坏 tmux `copy-mode`。
