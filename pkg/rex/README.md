# Rex Go SDK (`pkg/rex`)

A self-contained Go SDK for the [Rex](https://www.superlogical.com/rex/docs/automate/server-api) control and data protocols (`rex.control.v1`, `rex.data.terminal.v1`, `rex.data.bytes.v1`). [中文](README.zh-CN.md)

It provides two halves backed by one schema-generated type contract:

- **Client SDK (`pkg/rex/client`)** — connect to any Rex server (native Rex or custom bridges/hosts) with categorized, strongly-typed API sub-objects, typed event decoding, terminal streaming/resume, and byte-stream upload/download.
- **Server SDK (`pkg/rex/server`)** — implement a custom Rex-compatible server to plug your own terminal multiplexer, container runtime, or agent host directly into Rex.app and the `rex` CLI.

> Follows **Rex 1.1.0-preview.4** (API revisions `7..69`, schema in `pkg/rex/api/rex-help.json`). All packages under `pkg/rex` have zero internal Herdrex dependencies and only require `github.com/coder/websocket` (plus `github.com/google/uuid` for `pkg/rex/server`).

## Packages

| Package | Role |
| --- | --- |
| `pkg/rex` | Wire protocol constants, `*rex.Error`, `rex.IsErrorCode`, message envelopes, and simple `rex.View` helpers. |
| `pkg/rex/api` | Schema-generated request/response structs, session & terminal block event payloads, `ParseEvent` / `ParseSessionEvent` / `ParseBlockEvent`, `Methods` table, and embedded `HelpJSON` / `TerminalCreatorJSON` / `ViewerCreatorJSON` / `ViewerBlockAPIJSON`. |
| `pkg/rex/client` | Rex control & data client (`Dial`, `DialEnv`, reconnect, bounded/optional events, 13 categorized typed sub-objects, terminal streams & resume, bytes upload/download). |
| `pkg/rex/server` | Rex HTTP/WebSocket server (`/api/control`, `/api/data`, `/api/help`, `/llms.txt`), `Backend` interface, `Unsupported` default embedding, `NewWithBackend` / `Register`, middleware, typed event emitters, `slog.Logger`, and `PrincipalFunc`. |
| `pkg/rex/termstream` | `rex.data.terminal.v1` binary handshake frames, nonce-authenticated APC control messages (`resize`, `theme`, `child_exited`), streaming `Decoder`, and embedded `BlankSnapshot`. |
| `pkg/rex/termcodec` | Rex terminal input/output codec: encodes Rex key/chord/mouse/wheel/paste events into VT/xterm PTY bytes, tracks DECSET mouse/paste modes, parses streaming OSC 52 clipboard writes, and formats ANSI output to plain text or HTML. |

## Quick Start: Client SDK

### Connect & Call Typed APIs

`client.Conn` exposes 13 categorized sub-objects covering the full Rex control API and terminal and viewer block methods:

| Sub-object | Scope |
| --- | --- |
| `c.Server` | `Status`, `Version`, `Stop`, `ConfigReload`, `Whoami`, `HelpAll` |
| `c.Platform` | Apple permissions, pairing, Tailscale management |
| `c.Session` | `List`, `View`, `Attach`, `AttachAll`, `Detach`, `Bootstrap`, `Create`, `Destroy`, `SetLabel`, `Move`, `Help`, `ListClients` |
| `c.Window` | `New`, `Close`, `SetLabel`, `Focus`, `FocusNext`, `FocusPrevious`, `Move`, `Transfer` |
| `c.Block` | `CreatorList`, `NewSplit`, `New`, `Close`, `SetLabel`, `Describe`, `List`, `Detach`, `Move`, `Swap`, `Zoom`, `ResizePane`, `Event` |
| `c.Layer` | `FloatBlock`, `New`, `Close`, `Resize`, `Raise`, `Lower`, `SetState` |
| `c.Focus` | `Block`, `Direction`, `NextPane`, `PreviousPane`, `HistoryReverse` |
| `c.Ownership` | `OwnBlock`, `DisownBlock` |
| `c.Client` | `List`, `SetLabel`, `Key`, `Keymap`, `Action`, `Perform`, `Reply`, `Inspect`, `SetScript`, `UndoClose` |
| `c.Hosts` | `List`, `Put`, `Remove` |
| `c.Target` | `Resolve`, `Complete` |
| `c.Terminals` | All 22 `com.superlogical.terminal.*` block methods (`Write`, `Input`, `Drop`, `Resize`, `Format`, `Pwd`, `Title`, `Process`, `UploadBegin`, `DownloadBegin`, …) plus `Stream` and `Resume` |
| `c.Viewers` | All 32 `com.superlogical.viewer.*` block methods (`Open`, `Drop`, `Shortcuts`, `ShowView`, `Filter`, the 10 scroll methods, `ToggleWrap`, …) |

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

	// Connect via REX_SERVER (set inside Rex terminals), or use client.Dial(ctx, "unix:///path/to/rex.sock", opts)
	// or client.Dial(ctx, "http://127.0.0.1:7388", opts).
	c, err := client.DialEnv(ctx, &client.Options{
		Kind:          "cli",
		Name:          "my-tool",
		DisableEvents: true, // omit if you plan to read c.Events()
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

	// Call a terminal block method via c.Terminals.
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

For methods not yet in the generated schema (such as newer Snapshot-channel methods), fall back to `c.Call(ctx, method, payload, &out)` or `c.Do(ctx, method, payload)`.

### Events, Terminal Streams & File Transfers

```go
// Subscribe to a session and decode typed events.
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

// Open a terminal output stream (and resume after a drop).
stream, err := c.Terminals.Stream(ctx, sid, blockID)
if err == nil {
	parts, _ := stream.Read(ctx)
	for _, part := range parts {
		if part.Type == "" {
			fmt.Print(string(part.Output))
		}
	}
	// On disconnect, reconnect with: c.Terminals.Resume(ctx, stream.Token, stream.Consumed())
	stream.Close()
}

// Byte streams for upload_begin / download_begin tickets:
// n, err := c.Upload(ctx, ticket, reader)
// n, err := c.Download(ctx, ticket, writer)
```

### Client Options

- `ReconnectToken`: resume a prior client identity and keymap actions within the server's 60s reconnect window (from `c.Welcome.Client.ReconnectToken`).
- `APIRevision` / `APIMinRevision`: negotiate protocol revision range during `hello`.
- `DialContext` / `HTTPClient`: plug in custom transports (SSH tunnel, Tailscale, custom headers/TLS).
- `DisableEvents`: discard incoming server events for RPC-only callers so the internal queue never grows.
- `EventBuffer` + `OnEventDrop`: bound the event queue to prevent unbounded memory growth in long-running daemons.

---

## Quick Start: Server SDK

Embed `server.Unsupported` so unimplemented methods automatically return `not_supported`, override only what your host supports, and pass it to `server.NewWithBackend`:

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
	// Forward p.Data to your PTY / process and emit typed events:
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
	// Optional custom authentication principal:
	// srv.PrincipalFunc = func(r *http.Request) map[string]any { ... }

	http.ListenAndServe("127.0.0.1:7388", srv)
}
```

### What `pkg/rex/server` Handles for You

- **HTTP endpoints**: `/api/control` (`rex.control.v1`), `/api/data` (`rex.data.terminal.v1` and `rex.data.bytes.v1`), `/api/help`, and `/llms.txt`.
- **Browser protection**: rejects browser handshakes (requests with an `Origin` header) whose `Host` is not an IP address or `localhost` / `*.localhost` (Unix socket connections are exempt).
- **Protocol lifecycle**: `hello`/`welcome` revision negotiation, per-connection serialized requests, per-connection `outbox` with monotonic event `seq`, oversize `event_dropped` replacement, slow-client 8 MiB backpressure disconnect, 60s client reconnect recovery, and 5-minute idempotency caching (`idempotency_key`).
- **Built-in methods**: `server.whoami`, `client.list`, `client.set_label`, `session.detach`, `data.connect`, `help.all`, plus `block.method` and the top-level `com.superlogical.terminal.*` and `com.superlogical.viewer.*` dispatch.
- **Extensibility**: `server.WithMiddleware(...)` wraps control handlers, `server.WithHelp(...)` overrides the `/api/help` schema document, `srv.Handle(...)` adds custom methods, and `srv.UploadTicket` / `srv.DownloadTicket` mint one-time data tickets.

See [example_test.go](example_test.go) for a runnable end-to-end server + client example.

## Terminal Codec (`pkg/rex/termcodec`)

`pkg/rex/termcodec` bridges Rex terminal events and raw VT/xterm PTY byte streams with two clearly separated halves:

1. **Input encoding (Rex → PTY)**: strongly-typed `KeyEvent` / `MouseEvent` / `WheelEvent` / `PasteEvent` / `FocusEvent`, `EncodeKey`, `EncodeKeyChord`, `EncodeMouse`, `EncodeWheel`, `EncodePasteFor`, and the one-line `EncodeBlockEvent` dispatcher for `block.event`:
   ```go
   seq, err := termcodec.EncodeBlockEvent(p.Event, mouseModes.Mode(), mouseModes.PasteEnabled())
   if err != nil {
       return err
   }
   if len(seq) > 0 {
       _, _ = ptyFile.Write(seq)
   }
   ```
2. **Output decoding & formatting (PTY → Rex)**:
   - `MouseModes` — tracks DECSET 1000/1002/1003/1006 (mouse reporting) and 2004 (bracketed paste) from PTY output, resetting on RIS/DECSTR.
   - `OSC52Parser` + `DecodeOSC52Base64` — extracts OSC 52 clipboard payloads across chunk boundaries.
   - `StripANSI`, `TrimTrailingSpaces`, `ANSIToHTML` — formats terminal text for `com.superlogical.terminal.format`.

## View Model (`view.go`)

A `session.view` snapshot represents a session's UI topology as a four-level hierarchy (`View` → `Window` → `Layer` → `Node`/`Block`), separating layout geometry (`Node`/`Split` binary tree) from block metadata (`Blocks`):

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

    Layer "1" *-- "0..1" Node : Layout (geometry tree)
    Layer "1" *-- "0..*" Block : Blocks (metadata)

    Node "1" *-- "0..1" Split : Split (branch)
    Node ..> Block : BlockID (leaf)

    Split "1" o-- "1" Node : Before (left/top)
    Split "1" o-- "1" Node : After (right/bottom)
```

## Following a Newer Rex Release

Schema types, client sub-objects, and server interfaces/dispatch tables are generated from `pkg/rex/api/rex-help.json` and `pkg/rex/api/terminal_creator.json`:

```sh
tools/apidoc/update-rex.sh /path/to/rex
```

This starts an isolated throwaway Rex server (leaving any running Rex server untouched), exports its schema, and regenerates `pkg/rex/{api,client,server}` plus `internal/backend/aliases_gen.go`.
