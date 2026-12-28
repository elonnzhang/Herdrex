# Rex Go SDK（`pkg/rex`）

用于 [Rex](https://www.superlogical.com/rex/docs/automate/server-api) 控制面与数据面协议（`rex.control.v1`、`rex.data.terminal.v1`、`rex.data.bytes.v1`）的自包含 Go SDK。[English](README.md)

基于同一份由 Rex schema 生成的类型契约，提供双向能力：

- **Client SDK（`pkg/rex/client`）**：通过分类强类型子对象连接任意 Rex Server（原生 Rex 或自定义桥接/宿主），支持事件解码、终端流与断流续传、以及字节流上传/下载。
- **Server SDK（`pkg/rex/server`）**：快速实现一个兼容 Rex 协议的服务端，把你自己的终端复用器、容器运行时或 Agent 宿主直接接入 Rex.app 与 `rex` CLI 生态。

> 当前对齐 **Rex 1.1.0-preview.4**（API revision `7..69`，schema 位于 `pkg/rex/api/rex-help.json`）。`pkg/rex` 下所有子包均零依赖 Herdrex 内部实现，第三方依赖只有 `github.com/coder/websocket`（`pkg/rex/server` 额外使用 `github.com/google/uuid`）。

## 包结构

| 包 | 职责 |
| --- | --- |
| `pkg/rex` | 协议常量、`*rex.Error`、`rex.IsErrorCode`、wire 消息信封，以及轻量视图结构 `rex.View`。 |
| `pkg/rex/api` | 由 schema 生成的全部请求/响应结构体、session 与 terminal block 事件类型、`ParseEvent` / `ParseSessionEvent` / `ParseBlockEvent`、`Methods` 元数据表，以及内嵌的 `HelpJSON` / `TerminalCreatorJSON` / `ViewerCreatorJSON` / `ViewerBlockAPIJSON`。 |
| `pkg/rex/client` | Rex 客户端（`Dial`、`DialEnv`、重连、可选有界/禁用事件队列、13 个分类强类型子对象、终端流与续传、字节流上传/下载）。 |
| `pkg/rex/server` | Rex HTTP/WebSocket 服务端（`/api/control`、`/api/data`、`/api/help`、`/llms.txt`）、`Backend` 接口、默认 `Unsupported`、`NewWithBackend` / `Register`、中间件、类型安全事件发送、`slog.Logger` 与自定义 `PrincipalFunc`。 |
| `pkg/rex/termstream` | `rex.data.terminal.v1` 二进制握手帧、带 `nonce` 认证的内嵌 APC 控制帧（`resize`、`theme`、`child_exited`）、流式 `Decoder` 及内嵌空快照 `BlankSnapshot`。 |
| `pkg/rex/termcodec` | 终端输入/输出编解码：将 Rex 按键/组合键/鼠标/滚轮/粘贴事件编成 VT/xterm PTY 字节，追踪 DECSET 鼠标/粘贴模式，流式解析 OSC 52 剪贴板，以及 ANSI 转纯文本/HTML。 |

## 快速上手：Client SDK

### 连接与分类强类型调用

`client.Conn` 上按功能域挂载了 13 个分类子对象，覆盖全部 Rex 控制 API 与终端和 viewer block 方法：

| 子对象 | 覆盖能力 |
| --- | --- |
| `c.Server` | `Status`、`Version`、`Stop`、`ConfigReload`、`Whoami`、`HelpAll` |
| `c.Platform` | Apple 权限、设备配对、Tailscale 管理 |
| `c.Session` | `List`、`View`、`Attach`、`AttachAll`、`Detach`、`Bootstrap`、`Create`、`Destroy`、`SetLabel`、`Move`、`Help`、`ListClients` |
| `c.Window` | `New`、`Close`、`SetLabel`、`Focus`、`FocusNext`、`FocusPrevious`、`Move`、`Transfer` |
| `c.Block` | `CreatorList`、`NewSplit`、`New`、`Close`、`SetLabel`、`Describe`、`List`、`Detach`、`Move`、`Swap`、`Zoom`、`ResizePane`、`Event` |
| `c.Layer` | `FloatBlock`、`New`、`Close`、`Resize`、`Raise`、`Lower`、`SetState` |
| `c.Focus` | `Block`、`Direction`、`NextPane`、`PreviousPane`、`HistoryReverse` |
| `c.Ownership` | `OwnBlock`、`DisownBlock` |
| `c.Client` | `List`、`SetLabel`、`Key`、`Keymap`、`Action`、`Perform`、`Reply`、`Inspect`、`SetScript`、`UndoClose` |
| `c.Hosts` | `List`、`Put`、`Remove` |
| `c.Target` | `Resolve`、`Complete` |
| `c.Terminals` | 全部 22 个 `com.superlogical.terminal.*` 终端 block 方法（`Write`、`Input`、`Drop`、`Resize`、`Format`、`Pwd`、`Title`、`Process`、`UploadBegin`、`DownloadBegin` 等）以及 `Stream` / `Resume` |
| `c.Viewers` | 全部 32 个 `com.superlogical.viewer.*` block 方法（`Open`、`Drop`、`Shortcuts`、`ShowView`、`Filter`、10 个滚动方法、`ToggleWrap` 等） |

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
)

func main() {
	ctx := context.Background()

	// 在 Rex 终端内可直接用 DialEnv（读取 REX_SERVER），
	// 或显式传 client.Dial(ctx, "unix:///path/to/rex.sock", opts) / "http://127.0.0.1:7388"。
	c, err := client.DialEnv(ctx, &client.Options{
		Kind:          "cli",
		Name:          "my-tool",
		DisableEvents: true, // 如果需要消费 c.Events() 则不要设为 true
	})
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	sessions, err := c.Session.List(ctx)
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range sessions.Sessions {
		fmt.Printf("session %s (%s)\n", s.SessionID, s.Label)
	}

	if len(sessions.Sessions) > 0 {
		sid := sessions.Sessions[0].SessionID
		view, err := c.Session.View(ctx, &api.SessionViewParams{SessionID: sid})
		if err != nil && !rex.IsErrorCode(err, rex.CodeNotFound) {
			log.Fatal(err)
		}
		fmt.Printf("revision=%d windows=%d\n", view.Revision, len(view.Windows))
	}
}
```

对于尚未进入当前 schema 的方法（例如更新频道的新方法），可直接用底层 `c.Call(ctx, method, payload, &out)` 或 `c.Do(ctx, method, payload)` 兜底。

### 事件流、终端输出流与文件传输

```go
// 订阅会话并用 Event.Decode() 解码为强类型事件
_, err = c.Session.Attach(ctx, &api.SessionAttachParams{SessionID: sid})
go func() {
	for ev := range c.Events() {
		decoded, err := ev.Decode()
		if err != nil {
			continue
		}
		if se, ok := decoded.(*api.DecodedSessionEvent); ok {
			switch p := se.Payload.(type) {
			case api.SessionViewChanged:
				fmt.Println("view rev:", p.Revision)
			case api.BlockEvent:
				if tc, ok := p.Payload.(api.TitleChanged); ok {
					fmt.Println("title:", tc.Title)
				}
			}
		}
	}
}()

// 打开终端输出流（断线时可用 Token + Consumed 续传）
stream, err := c.Terminals.Stream(ctx, sid, blockID)
if err == nil {
	parts, _ := stream.Read(ctx)
	for _, part := range parts {
		if part.Type == "" {
			fmt.Print(string(part.Output))
		}
	}
	// 断流续传：c.Terminals.Resume(ctx, stream.Token, stream.Consumed())
	stream.Close()
}

// 配合 upload_begin / download_begin 票据进行 rex.data.bytes.v1 字节流传输：
// n, err := c.Upload(ctx, ticket, reader)
// n, err := c.Download(ctx, ticket, writer)
```

### 常用 `client.Options`

- `ReconnectToken`：传入上次连接的 `c.Welcome.Client.ReconnectToken`，在服务端 60 秒窗口内恢复原 `client_id` 与已声明的 keymap 动作。
- `APIRevision` / `APIMinRevision`：`hello` 握手时协商协议版本区间。
- `DialContext` / `HTTPClient`：注入自定义传输层（SSH 隧道、Tailscale、自定义鉴权头或 TLS）。
- `DisableEvents`：纯 RPC 调用方开启后直接丢弃服务端推送事件，避免内部队列积压。
- `EventBuffer` + `OnEventDrop`：为长驻进程设置事件队列上限，满时丢弃最旧事件并回调通知。

---

## 快速上手：Server SDK

只需内嵌 `server.Unsupported`（未实现的方法自动返回 `not_supported`），按需覆盖你支持的方法，再用 `server.NewWithBackend` 启动即可：

```go
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

type MyHost struct {
	server.Unsupported
	srv *server.Server
}

func (h *MyHost) ServerStatus(context.Context, *server.Client) (*api.ServerStatusResult, error) {
	return &api.ServerStatusResult{
		PID:    int64(os.Getpid()),
		HostID: api.Ptr("host:my-custom-server"),
	}, nil
}

func (h *MyHost) SessionList(context.Context, *server.Client) (*api.SessionListResult, error) {
	return &api.SessionListResult{
		Sessions: []api.SessionInfo{{SessionID: "session:1", Label: "main"}},
	}, nil
}

func (h *MyHost) SessionAttach(_ context.Context, c *server.Client, p *api.SessionAttachParams) (*api.SessionAttachResult, error) {
	h.srv.Attach(c, p.SessionID)
	return &api.SessionAttachResult{
		View: api.View{Revision: 1, SessionID: api.Ptr(p.SessionID), Label: api.Ptr("main")},
	}, nil
}

func (h *MyHost) TerminalWrite(_ context.Context, _ *server.Client, t api.BlockTarget, p *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	// 将 p.Data 写入你的 PTY / 进程，并推送类型安全事件：
	server.SendBlockEvent(h.srv, t.SessionID, t.BlockID, api.TitleChanged{Title: "active"})
	return &api.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (h *MyHost) DataSource(_ context.Context, _ *server.Client, r server.DataRequest) (func(context.Context, *server.DataStream), error) {
	return func(ctx context.Context, st *server.DataStream) {
		_ = st.Send(ctx, termstream.BlankSnapshot)
		_ = st.Send(ctx, termstream.Resize(st.Nonce, 80, 24, 0, 0, ""))
		_ = st.Send(ctx, []byte("hello from "+r.BlockID+"\r\n"))
		<-ctx.Done()
	}, nil
}

func main() {
	host := &MyHost{}
	srv, err := server.NewWithBackend(host)
	if err != nil {
		panic(err)
	}
	host.srv = srv
	srv.Logger = slog.Default()
	// 可选：接入自定义认证体系
	// srv.PrincipalFunc = func(r *http.Request) map[string]any { ... }

	http.ListenAndServe("127.0.0.1:7388", srv)
}
```

### `pkg/rex/server` 内置提供的能力

- **HTTP 入口**：`/api/control`（`rex.control.v1`）、`/api/data`（`rex.data.terminal.v1` 与 `rex.data.bytes.v1`）、`/api/help` 与 `/llms.txt`。
- **浏览器安全防护**：拒绝带 `Origin` 头但 `Host` 不是 IP 地址或 `localhost` / `*.localhost` 的 WebSocket 握手，防 DNS rebinding（Unix socket 连接豁免）。
- **协议生命周期**：`hello`/`welcome` 版本协商、单连接请求串行执行、每连接独立 `outbox` 与单调递增事件 `seq`、超大事件原位替换为同 `seq` 的 `event_dropped`、慢客户端 8 MiB 背压断开、60 秒断线重连恢复、以及 5 分钟幂等去重缓存（`idempotency_key`）。
- **内置方法与分发**：自动回答 `server.whoami`、`client.list`、`client.set_label`、`session.detach`、`data.connect`、`help.all`，并统一分发 `block.method` 与顶层 `com.superlogical.terminal.*`、`com.superlogical.viewer.*` 调用。
- **扩展点**：`server.WithMiddleware(...)` 包装控制面 handler、`server.WithHelp(...)` 替换 `/api/help` schema、`srv.Handle(...)` 注册自定义方法、`srv.UploadTicket` / `srv.DownloadTicket` 签发一次性数据票据。

完整可运行的双向示例见 [example_test.go](example_test.go)。

## 终端编解码（`pkg/rex/termcodec`）

`pkg/rex/termcodec` 负责在 Rex 终端事件与原始 VT/xterm PTY 字节流之间做转换，分为职责清晰的两半：

1. **输入编码（Rex → PTY）**：强类型 `KeyEvent` / `MouseEvent` / `WheelEvent` / `PasteEvent` / `FocusEvent`、`EncodeKey`、`EncodeKeyChord`、`EncodeMouse`、`EncodeWheel`、`EncodePasteFor`，以及直接处理 `block.event` 的一行分发入口 `EncodeBlockEvent`：
   ```go
   seq, err := termcodec.EncodeBlockEvent(p.Event, mouseModes.Mode(), mouseModes.PasteEnabled())
   if err != nil {
       return err
   }
   if len(seq) > 0 {
       _, _ = ptyFile.Write(seq)
   }
   ```
2. **输出解析与格式化（PTY → Rex）**：
   - `MouseModes`：从 PTY 输出流追踪 DECSET 1000/1002/1003/1006（鼠标上报）与 2004（bracketed paste）模式，并在 RIS/DECSTR 时复位。
   - `OSC52Parser` + `DecodeOSC52Base64`：跨分片提取并解码 OSC 52 剪贴板写入。
   - `StripANSI`、`TrimTrailingSpaces`、`ANSIToHTML`：满足 `com.superlogical.terminal.format` 的纯文本、去尾空格与 HTML 渲染需求。

## 视图模型（`view.go`）

`session.view` 快照用四级拓扑结构（`View` → `Window` → `Layer` → `Node`/`Block`）描述一个会话的界面状态，将几何排版树（`Node`/`Split` 二叉递归）与块元数据（`Blocks`）分离：

```mermaid
classDiagram
    class View {
        +int Revision
        +string SessionID
        +string Label
        +*string ActiveWindowID
        +[]Window Windows
    }

    class Window {
        +string WindowID
        +string Label
        +*string FocusedBlockID
        +*string ZoomedBlockID
        +*string TiledZoomedBlockID
        +[]Layer Layers
    }

    class Layer {
        +string LayerID
        +string Kind
        +[4]float64 Bounds
        +string State
        +*Node Layout
        +[]Block Blocks
    }

    class Node {
        +[4]float64 Rect
        +string BlockID
        +*Split Split
    }

    class Split {
        +string SplitID
        +string Direction
        +float64 Ratio
        +*Node Before
        +*Node After
    }

    class Block {
        +string BlockID
        +string Label
        +string CreatorName
        +string Flavor
        +string HostID
        +string Owner
    }

    View "1" *-- "0..*" Window : Windows
    View ..> Window : ActiveWindowID

    Window "1" *-- "1..*" Layer : Layers (0=tiled, 1..=floating)
    Window ..> Block : FocusedBlockID
    Window ..> Block : ZoomedBlockID
    Window ..> Block : TiledZoomedBlockID

    Layer "1" *-- "0..1" Node : Layout (几何排版树)
    Layer "1" *-- "0..*" Block : Blocks (块元数据)

    Node "1" *-- "0..1" Split : Split (分支节点)
    Node ..> Block : BlockID (叶子节点)

    Split "1" o-- "1" Node : Before (左/上子树)
    Split "1" o-- "1" Node : After (右/下子树)
```

## 跟随新版 Rex 升级

类型定义、Client 分类子对象以及 Server 接口与分发表均由 `pkg/rex/api/rex-help.json` 和 `pkg/rex/api/terminal_creator.json` 自动生成：

```sh
tools/apidoc/update-rex.sh /path/to/rex
```

该脚本会用独立临时 `HOME` 拉起一个隔离的 Rex Server（不触碰正在运行的 Rex），导出其 schema 并重新生成 `pkg/rex/{api,client,server}` 以及 `internal/backend/aliases_gen.go`。
