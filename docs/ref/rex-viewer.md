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

`viewer.drop` 补充：没有 `path` 也没有 `data` 的 file 或 data 条目、路径不存在或是相对路径的 file，都回答 `send`;kind 不认识但带 `data` 的当作 data;`at` 不影响。终端上的 `drop` 对带 path 的文件回答 `{}`。

## Herdrex 的实现(hc)

- viewer 是一个跑 `herdrex view --control SOCK -- PATH...` 的 hc 终端，带 label `rex.flavor=com.superlogical.viewer.file` 和 `rex.viewer_control=SOCK`。socket 在 `$TMPDIR/herdrex-UID/` 下，名字 12 个十六进制字符，避开 macOS 104 字节的限制。
- `viewer.open` 和 `viewer.drop` 经 socket 交给程序，程序关闭时删掉 socket 和存放 drop 内容的 `SOCK.d`。
- 只在本机做 viewer:远程机器上的 hc 终端和 `--remote` 都不做(拒绝为 `refused`),tmux 和 herdr 后端也不做。
- describe_block 的 api 用原生的方法，事件只列 Herdrex 会发的(去掉 progress_report、url_clicked)。
- 还没做：需要 `send` 数据流的 drop(没有 path 的文件、目录)回答 `refused`,原生是 `send`;`with` 之外的 opener 推断(由 block 自己调用时)。
