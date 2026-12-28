# Rex viewer block 的原生行为(实测)

在 Rex 1.1.0-preview.2(API revision 64)隔离 server 上实测，2026-12-24。Herdrex 模仿 viewer 时以此为准。字段和方法的完整 schema 在 `pkg/rex/api/rex-help.json` 的 `block_types`，revision 说明在 `rex-revisions.json` 的 60、63、64。

## creator 与 flavor

`block_creator.list` 里的条目：

- creator `com.superlogical.viewer`，title `Viewer`，description `Shows a file on the machine where the block is running.`
- 唯一的 flavor `com.superlogical.viewer.file`，name `file`，title `Viewer`。
- `options_schema` 只有 `path`：绝对路径或 `~` 开头。省略时 block 是空的，等 `open` 或拖放。
- `ui: ["terminal"]`：它和终端一样走终端数据流，客户端按终端画。
- `drop: ["file", "directory", "text/plain"]`
- `open: [{"types": ["*/*"], "rank": "fallback", "many": true}]`
- creator 的 `api.methods` 只列 `drop` 和 `open`，没有 events。

## block 的属性

- label 是 `file`(不是文件名)。
- `creator_name` 是 `com.superlogical.viewer`，`flavor` 是 `com.superlogical.viewer.file`。
- 在 view、`list_blocks`、`describe_block` 里带 `ui`、`drop`、`layer_id`、`host_id`，和终端 block 一样。
- `describe_block` 的 `api.methods`:blob_read、clear、clipboard_read、drop、format、input、modes、open、process、program_status、pwd、reset、resize、set_theme、size、title、write。
- 终端独有的 input_mode、ports、list_dir、upload_begin、download_begin、program_resume_records 对 viewer 返回 `method_not_found`。
- `describe_block` 的 `api.events`:bell、clipboard_written、desktop_notification、progress_report、pwd_changed、selection_copied、size_changed、title_changed、url_clicked。
- 其余方法的回答：`process` 是 `{"last_exit":null}`,`pwd` 是 `{}`,`program_status` 是 `{"records":[]}`,`title` 是当前显示的文件名，`modes`、`size`、`format` 和终端一样。

## 创建

- layout 里写 `{"block": {"flavor": "com.superlogical.viewer.file", "options": {"path": "..."}}}`,`session.new_split`、`new_window`、`create` 都能建。
- `session.open_items`:在 `opener` 的 pane 旁边分屏，`direction` 决定方向(省略时分较长的一边),新 block 获得焦点，调用的 client 成为 owner(`block_owner_changed` reason `create`)。返回 `{block_id, flavor, mime, revision}`。
- `open_items` 打开不存在的文件返回 `not_found`(404):`cannot open missing.txt: no such file or directory`。
- 多个 item 时 viewer 拿到全部(`many`),先显示 `index` 那个。

## `viewer.open`

| 输入 | 回答 |
|---|---|
| 有效的文件或目录 | `{}`,替换当前显示 |
| 路径不是绝对路径 | `refused` 403:`cannot open relative.txt: its path is not absolute` |
| 文件不存在 | `refused` 403:`cannot open PATH: stat PATH: no such file or directory` |
| kind 是 directory 但路径是文件 | `refused` 403:`cannot open PATH: it is not a folder` |
| kind 是 `data` | `{"declined":true}` |
| items 为空 | `refused` 403:`there are no items to open` |
| index 越界 | `refused` 403:`there is no item 3 to open: the list has 1, counted from 0` |

## `viewer.drop`

| 输入 | 回答 |
|---|---|
| 带 `path` 的文件 | `{}`,原地显示，不复制 |
| 带 `data`(base64)的条目 | `{}`,显示这段内容 |
| 不带 `path` 的文件 | `{"send":[{"item":0,"ref":"drop:..."}]}`,等内容传完再换 |
| 不带 `path` 的目录 | `refused` 403:`cannot show far: a folder from another machine cannot be shown` |
| items 为空 | `refused` 403:`nothing was dropped` |
| 带 `at` | 同上，位置不影响结果 |

只显示第一个 item。

## 事件

- 创建：`block_created`(带 creator_name、flavor、label `file`、ui、drop),`block_owner_changed`,`session_view_changed`。
- 显示的文件变化：`title_changed`,title 是文件名。
- resize:`size_changed`。
- 用户关掉 viewer:`block_closed` reason `exit`。

## 按键

- `q` 和 `escape` 都关掉 viewer(进到目录里的文件后按 escape 也是关闭，不是返回)。
- `tab` 在不同视图间切换(text、hex、table、info 等，取决于类型);`x` 切到 hex;`i` 在右侧显示或隐藏详情。
- 文本：`w` 换行，`#` 行号;CSV:`t` 表头;`R` 重新读取。
- 目录和压缩包：`]`、`[` 下一个、上一个，`enter` 进入，`backspace` 返回上一层，`n` 显示或隐藏文件列表，`/` 过滤。
- 多个 item:`]`、`[` 切换，`}`、`{` 到最后、最前(revision 63)。

## 各类型的画面(90x14)

第一行左边是文件名，右边是视图名和位置;最后一行是按键提示。

文本(`text/plain`、`text/markdown`):

```
a.txt                                                                          text  1-3/3
  1 hello viewer
  2 line two
  3         indented

tab hex · i details · w wrap · # numbers · R reload · q close
```

JSON(`application/json`)按格式化后的内容显示：

```
d.json                                                                         json  1-7/7
  1 {
  2   "a": 1,
...
tab text · x hex · i details · w wrap · # numbers · R reload · q close
```

CSV(`text/csv`)按表格：

```
t.csv                                                                         table  1-2/2
    name   qty
  1 apple  3
  2 pear   5

tab text · x hex · i details · t header · R reload · q close
```

空文件：

```
empty.txt                                                                             text
(empty)
```

二进制(`application/x-mach-o`)显示信息卡：

```
bin.dat                                                                               info

  bin.dat

  Type       macOS program
  Size       300 bytes
  Modified   2026-12-24 18:19
  Mode       -rw-r--r--
  MIME type  application/x-mach-o

tab text · x hex · i details · R reload · q close
```

hex 视图：

```
a.txt                                                      hex  100% of 32 bytes
00000000  68 65 6c 6c 6f 20 76 69  65 77 65 72 0a 6c 69 6e  |hello viewer.lin|
```

图片(`image/png`)用 kitty graphics 的 Unicode 占位符画，第一行写尺寸 `image  3840 x 2160`。

目录(`inode/directory`):

```
dir                                                                        folder  2 items
  one.txt           │
  sub/              │   dir
                    │
                    │   Type        Folder
                    │   Contents    1 file, 1 folder
                    │   Total size  2 bytes
                    │   Modified    2026-12-24 18:19
                    │   Mode        drwxr-xr-x
] next · [ previous · n list · / filter · tab info · i details · R reload · q close
```

进入目录里的文件后，第一行变成 `dir · one.txt · 1 of 2`,提示里多出 `backspace out`。

压缩包(`application/x-compressed-tar`、`application/zip`)和目录一样列出条目，右侧信息卡写 `Tar archive, gzip` 或 `Zip archive`、`Unpacked` 和 `Size`。

## 补充实测(open_items、layout、drop)

同一个隔离 preview2 server 上补测的回答，Herdrex 的测试按这些写。

layout 里的 viewer:

| `options` | 回答 |
|---|---|
| `{"path": "rel.txt"}` | `bad_request`:`creating "com.superlogical.viewer.file": path: "rel.txt" is not an absolute path and does not start with ~` |
| `{"path": 5}` | `bad_request`:`creating "com.superlogical.viewer.file": decoding flavor options: json: cannot unmarshal number into Go struct field Options.path of type string` |
| 不存在的绝对路径、`~/...`、未知字段、空 | 建出 block，在画面里显示原因 |

viewer 上共用的终端方法：`pwd` 是 `{}`,`process` 是 `{"last_exit":null}`,`program_status` 是 `{"records":[]}`。

`session.open_items` 的拒绝：

| 输入 | 回答 |
|---|---|
| items 为空 | `bad_request`:`input: validating: items must hold at least one item` |
| index 越界 | `bad_request`:`input: validating: index 3 is outside items, which holds 1, counted from 0` |
| 相对路径 | `bad_request`:`input: validating: item 0: the path "a.txt" is not absolute` |
| index 那项没有 path | `bad_request`:`input: validating: item 0: path is required for the item at index` |
| kind 是 data | `bad_request`:`input: validating: item 0: cannot open an item of kind "data", only a file or a directory` |
| kind file 但是目录 | `bad_request`:`cannot open sub: it is not a regular file` |
| kind directory 但是文件 | `bad_request`:`cannot open a.txt: it is not a directory` |
| direction 不对 | `bad_request`:`decoding input: unknown split direction "up"` |
| `with` 是 shell | `not_supported`:`blocks of flavor "com.superlogical.terminal.shell" do not open items` |
| `with` 不存在 | `not_found`:`block flavor not found: "com.nope.x"` |
| opener 不存在 | `not_found`:`block block:... not found in any window` |
| host_id 是别的机器 | `not_supported`:`item 0 is on another machine, and opening items there is not supported yet` |

`name` 的扩展名决定 mime(`a.txt` 起名 `x.json` 得到 `application/json`),调用方给的 `mime` 不算数。

`viewer.drop` 补充(只看第一个 item):

| 第一个 item | 回答 |
|---|---|
| file,`path` 是本机存在的普通文件 | `{}`,原地显示 |
| file,其他情况(没有 path、路径不存在、相对路径、是目录、带 `data` 也一样) | `send` |
| directory,`path` 是本机存在的目录 | `{}` |
| directory,其他情况 | `refused`:`cannot show NAME: a folder from another machine cannot be shown`,NAME 默认 `Dropped folder` |
| data 或不认识的 kind,带 `data` | `{}`,90000 字符的 base64 也收 |
| data 或不认识的 kind,不带 `data` | `send` |
| `data` 不是 base64 | `bad_request`:`decoding input: json: cannot unmarshal string into Go struct field BlockDropInput.items.0.data of type []uint8: illegal base64 data at input byte 0` |

标题：有 `name` 用 `name`;没有时 file 是 `Dropped file`,data 的 mime 是文本类(text/plain、application/json、application/yaml)时是 `Dropped text`,其他是 `Dropped data`。类型按标题的扩展名和内容判断，不看 drop 给的 mime(application/json 的无名数据按纯文本显示)。终端上的 `drop` 对带 path 的文件回答 `{}`。

### `send` 之后的数据流

- ref 是 `drop:` 加 26 个大写 base32 字符。客户端用 `data.connect`(`data_ref_id` 是 ref,`subprotocol` 是 `rex.data.bytes.v1`)拿 ticket。不认识的 ref 也给 ticket,到流上才失败。
- 握手后 viewer 立刻发一条空的 binary 消息，表示它的输出结束。客户端发 tar,再发一条空消息表示输入结束;只关连接不发空消息，viewer 不显示。
- tar 里只能有一个普通文件，名字随意，显示用 item 的标题。
- 结束码：成功 1000;tar 坏了、截断、两个条目、条目是目录都是 4006 `data stream broke a rule`;ref 不认识、已经用过、subprotocol 不对是 1008 `data provider unavailable`;被同一 block 上更新的 drop 取代是 1001 `data provider canceled`,内容不显示。

## Herdrex 的实现

三个后端共用 `internal/backend/viewers.go` 的 `backend.Viewers`,各自实现 `ViewerHost`(找出 viewer 的 socket、opener、建分屏、block 大小)。

- viewer 是一个跑 `herdrex view --control SOCK` 的 pane。socket 在 `$TMPDIR/herdrex-UID/` 下，名字 12 个十六进制字符，避开 macOS 104 字节的限制。这个文件夹必须属于当前用户、权限 0700、不是符号链接，否则不建 viewer。
- `session.open_items` 把完整 item（`kind`/`name`/`path` 和按 `name` 探测的 `mime`）以及先显示的 `index` 写在控制 socket 旁的清单文件 `SOCK.items`（权限 0600）；`herdrex view` 启动时读取后删掉它，`--index` 显式给出时覆盖清单里的 `index`。所有 item 都有 path 且路径总长（每项另计 1 字节）不超过 32 KiB 时，路径列表仍附在 `--` 之后以保持兼容；超过 32 KiB 或有 item 没有 path 时，argv 里不再有 `--` 和路径。清单写不进时：短路径列表已附在 argv 时 viewer 仍会启动并按这些路径显示（没有清单里的 `name` 和探测的 `mime`）；items 放不进 argv 时 `session.open_items` 在启动前返回 500 错误（`cannot write the viewer's items` 或 ViewerDir 不安全的错误），不会启动空 viewer。清单不存在时回退到 argv 路径（bridge 传入的路径保持原样，不含 `name`/`mime`）；清单读不出（不是不存在）或 JSON 损坏时 `herdrex view` 报错不启动。直接运行 `herdrex view FILE...` 时仍按原来的方式把相对路径转成绝对路径。
- `viewer.open` 和 `viewer.drop` 经 socket 交给程序。drop 的内容存在 `SOCK.d`,程序关闭时删掉 socket 和 `SOCK.d`。被 SIGKILL 的 viewer 留下的，建下一个 viewer 前清掉：连不上且超过一分钟的 `.sock` 连同它的 `SOCK.d` 和 `SOCK.items` 一起删除；socket 已经不存在、自身超过一分钟的孤儿 `*.sock.d` 和 `*.sock.items` 也会删除（存在且一分钟内的不动）。
- `send` 的数据流由 `Common.DataUpload` 接收:终端 drop 的 ref 由 `common` 自己处理，其他 ref 交给 `ViewerDropUpload`。一次 viewer drop 最多收 256 MiB,超过算 1011。全服务同时最多 64 个等待内容的 viewer drop ref（与终端的 64 个分开计），满了返回 `too_large`(413)。没人打开的 ref 一分钟后作废。显示成功的新 drop 会删除该 viewer 上一个 drop 的副本；失败、被取代或取消的 drop 立即删掉自己的副本；同一 viewer 的 drop 串行显示，不同 viewer 互不阻塞。因此每个 viewer 的 `SOCK.d` 稳态只保留当前显示的一个副本，`SOCK.d` 本身由 viewer 退出或启动时 sweep 删除。
- 只在本机做 viewer:`--remote` 下 `block_creator.list` 只有终端，远程机器上的 hc 终端做 opener 时拒绝为 `refused`。viewer 只在 darwin/linux 上提供（需要 OpenTTY），其他系统（Windows、BSD 等）不宣告 viewer creator。
- describe_block 的 api 用原生的方法，事件只列 Herdrex 会发的(去掉 progress_report、url_clicked)。
- 原生的 `open_items` 在调用方本身是 block 时以它为 opener。Herdrex 的调用方都是外部 client,没有这种情况。

### hc

viewer 是带 label `rex.flavor=com.superlogical.viewer.file` 和 `rex.viewer_control=SOCK` 的 hc 终端。桥接只在下面条件都满足时才把它当 viewer（否则一律是 shell）：本后端启用了 viewer（`ViewersEnabled`，即 `--remote` 之外、且不是只服务远端机器的 host）；终端在本机（没有 machine 名）；带 `rex.flavor=com.superlogical.viewer.file` label；`rex.viewer_control` 是绝对路径，直接位于本后端私有的 `ViewerDir` 下（`filepath.Dir(SOCK)` 等于 `ViewerDir`）并以 `.sock` 结尾；`ViewerDir` 属于当前用户、权限 0700、不是符号链接。`ViewerSocket` 走同一套校验。远端机器上的 hc 终端不是 viewer；`--remote` 下以及只服务远端机器的 host（包括 `--multi-host` 派生的远端机器实例）也不宣告 viewer creator。

### tmux

- 新 pane 直接以 `herdrex view --control SOCK` 为命令启动（`session.open_items` 时可能另带 `--index N` 和 `-- PATH...`，路径太多或有空路径时不再带 `--` 和路径；直接开 `path` 时带 `-- PATH`），桥接从 `pane_start_command` 认出它：按 tmux 的引号规则(双引号、含 `"` 时用单引号、反斜杠、空串为 `''`)拆开，`--` 之前有 `--control`、它后面的 socket 在上面那个文件夹里且以 `.sock` 结尾就算。没用 pane option 标记，因为 option 要在 pane 建好后再设，中间有窗口能看到未标记的 pane。
- 桥接重启后照样认得出：`pane_start_command` 跟着 pane 走。
- viewer 程序退出时 tmux 关掉 pane。

### herdr

- Herdr 0.9.5 的 `pane.split` 只能起用户的 shell,只有 `layout.apply` 的 pane 节点(`command: [...]`)能直接起命令，而它总是新建一个 tab。所以建 viewer 分几步，在 `refreshMu` 下做：先按要求的位置建一个占位 pane;在同一 workspace 里 `layout.apply` 起 viewer;用 `pane.report_metadata` 给它写 token `rex_flavor`、`rex_viewer`(socket 的 12 位名字，Herdr 的值限 80 个字符);`pane.move` 到占位 pane 旁边(向右，比例 0.5);再关掉占位 pane。viewer 接过占位 pane 的位置和比例，那个空 tab 随之关闭。冷启动约 0.06 秒。
- 桥接从 `pane.get` 和 `session.snapshot` 里的 token 认出 viewer。
- 早先试过在占位 pane 的 shell 里打 `exec herdrex view ...`,真实环境里 shell 启动时的提示(例如 mise trust)会吃掉输入，已放弃。
- Herdr 在命令退出时关掉 pane。Herdr 自己重启后 token 丢失，pane 会以 shell 重新起来，不再是 viewer。

## Rex 1.1.0-preview.4 按键方法(实测)

在隔离的 Rex `1.1.0-preview.4`(API revision 69)上实测，2026-12-25。

- `block_creator.list` 的 `com.superlogical.viewer` 列出 32 个方法(`open`、`drop` + 30 个按键方法)和 45 条 `api.keys`；`session.describe_block` 列出 47 个方法(32 个 viewer 方法 + 15 个共用终端方法)和 45 条 `api.keys`。
- 所有 30 个方法在 `api.methods.<name>.action` 里都有 `title` 和 `description`，其中 10 个滚动与步进方法(`scroll_down`/`up`/`left`/`right`、`page_down`/`up`、`half_page_down`/`up`、`select_next`/`previous`)带 `repeats: true`。
- 除 `shortcuts` 返回 `{"actions": [...]}` 外，其余 29 个方法成功时均返回 `{}`。

### `shortcuts` 与状态适用性

`shortcuts` 返回当前状态下所有可用的 action，每项为 `{"method", "title", "description", "keys"?}`（无默认按键的 `show_view` 省略 `keys`），按固定顺序排列。对当前状态不适用的方法，调用时返回 `conflict`(409)：`conflict: action "<name>" does not apply now`；viewer 界面未启动时返回 `conflict`(409)：`conflict: the block's user interface is not running`。

各状态实测的 `shortcuts` 数量与关键差异：

| 状态 | `shortcuts` 数量 | 适用规则 |
|---|---:|---|
| 空 viewer(无文件) | 2 | 仅 `close`、`shortcuts`；其余全部 `conflict` |
| 文本(`text`) / JSON(`json`) | 20 | 含 `toggle_wrap`、`toggle_line_numbers`、`toggle_hex`、`toggle_inspector`、10 个滚动、`next/previous/show_view`、`reload`、`close`、`shortcuts` |
| CSV(`table`) | 19 | 有 `toggle_header`，无 `toggle_wrap`、`toggle_line_numbers` |
| 二进制(`info`) / `hex` 视图 | 18 | 无 `toggle_wrap`、`toggle_line_numbers`、`toggle_header` |
| 目录(`folder`)根目录 | 24 | 含 6 个列表导航(`select_*`、`toggle_navigator`、`filter`)与 `open_entry`，无 `toggle_hex`、`go_parent`、`clear_filter` |
| 目录进入文件后 / 过滤后 | 25 | 进入条目后出现 `go_parent`（文件条目不再适用 `open_entry`）；过滤后出现 `clear_filter` |
| 压缩包(`zip`)根目录 | 25 | 同目录，另含 `toggle_hex` |
| 多文件(`open_items` 3 个文件，当前为文本) | 26 | 文本的 20 项 + 6 个列表导航(`select_*`、`toggle_navigator`、`filter`) |

### 参数校验与特殊错误(实测)

参数校验优先于“当前状态是否适用”检查（即使 viewer 为空或 UI 未启动也先报 `bad_request`）：

| 方法与输入 | 回答 |
|---|---|
| `show_view` `{"view": ""}` | `bad_request` 400: `input: validating: view is empty` |
| `show_view` `{"view": "bogus"}` | `bad_request` 400: `input: validating: there is no view "bogus": use one of image, table, json, archive, folder, text, hex, info` |
| `show_view` 合法视图但该文件不支持(如文本调 `table`) | `conflict` 409: `The table view cannot show this file.` |
| `show_view` `{"view": "info"}` | 所有非空文件/目录/压缩包均返回 `{}` |
| `filter` `{}`(缺 `text`) | `bad_request` 400: `validating input: validating root: required: missing properties: ["text"]` |
| `filter` `{"text": ""}` | `bad_request` 400: `input: validating: text is empty` |
| `filter` `{"text": "alp"}` 在无列表的单文件上 | `conflict` 409: `conflict: action "filter" does not apply now` |
| `filter` 在目录/压缩包/多文件上(即使无匹配项) | `{}`；同时显示隐藏的列表，当前画面文件不变 |
| `clear_filter` 无激活过滤时 | `conflict` 409: `conflict: action "clear_filter" does not apply now` |
| `select_previous` 已在首项 | `conflict` 409: `This is the first item.` |
| `select_next` 已在末项 | `conflict` 409: `This is the last item.` |
| `select_first` / `select_last` 已在首/末项 | `{}` |
| `toggle_hex` 连调两次 | 第一次切到 `hex`，第二次回到之前的视图 |
| `close` | 返回 `{}` 后关闭 viewer，触发 `block_closed`(reason `exit`) |

### Herdrex 的控制通道扩展

- `internal/viewer/control.go` 保持 `open` 请求格式兼容，在单行 JSON 协议上增加 `method`/`args` 与带 `error_code`(`bad_request`/`conflict`/`refused`)及 `result` 的应答；控制 socket 最多同时处理 16 个连接（`maxControlConns`，多的在监听队列等待），`Viewer.Do` 和 `Viewer.Shortcuts` 仍在 `Run` 的主事件循环里串行执行。
- `close` 先把 `{}` 写回控制 socket，再通过回调信号通知主循环退出，避免进程提前退出导致调用方收不到应答。
- `internal/backend/viewers.go` 的 `Viewers`(三后端共用)把 32 个 viewer 方法通过 `callViewer` 转发到控制 socket，`ViewerShowView` 和 `ViewerFilter` 在拨号前先做参数校验，与原生顺序一致。
- `client.action` 支持 `com.superlogical.viewer.*` 块动作（如 `viewer.scroll_down`），按目标 block 的 creator 路由到 block 方法表；动作的 creator 与目标 block 不符（viewer 动作打到终端、终端动作打到 viewer）返回 `not_found`，服务端 Lua 动作仍返回 `not_supported`。
