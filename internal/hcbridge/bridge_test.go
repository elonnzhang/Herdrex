package hcbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func startTestBridge(t *testing.T, scope string) (*hc.FakeServer, *Bridge, *httptest.Server) {
	t.Helper()
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })

	client := hc.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })

	b := New(client, fs.CoreID(), scope)
	t.Cleanup(b.Close)

	ts := httptest.NewServer(b.Handler())
	t.Cleanup(ts.Close)
	return fs, b, ts
}

func TestBridgeEndToEndOpsStreamingStatusAndUploads(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	fs.AddMachine(hc.Machine{Name: "gpu-node", Connected: true})
	fs.AddMachine(hc.Machine{Name: "sandbox", Connected: true, Temporary: true})

	// Seed a wild local terminal + herdr-app labeled terminal + remote terminal.
	t1 := fs.AddTerminal(hc.Terminal{Name: "main", CWD: "/tmp/projA", Argv: []string{"zsh"}})
	fs.SetHistory(t1, []string{"old-line-1", "old-line-2"})
	fs.SetScreen(t1, []byte("PROMPT-T1> "))
	tHerdr := fs.AddTerminal(hc.Terminal{
		CWD:    "/tmp/herdrproj",
		Labels: hc.Labels{"herdr.space": "sp1", "herdr.tab": "tab1"},
	})
	tGPU := fs.AddTerminal(hc.Terminal{
		Address: "gpu-node/t8",
		Host:    "gpu-node",
		Name:    "train",
		CWD:     "/srv/ml",
	})
	_ = fs.AddTerminal(hc.Terminal{Address: "sandbox/t9", Host: "sandbox", CWD: "/tmp/sb"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go b.Watch(watchCtx)

	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "test-rex"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	// 1. session.bootstrap returns sessions including local projA, herdrproj, and @gpu-node/ml (excluding sandbox).
	var boot struct {
		AttachAll struct {
			Sessions []struct {
				SessionID string `json:"session_id"`
				Label     string `json:"label"`
			} `json:"sessions"`
		} `json:"attach_all"`
	}
	if err := rc.Call(ctx, "session.bootstrap", map[string]any{"event_scope": "all"}, &boot); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, s := range boot.AttachAll.Sessions {
		labels[s.Label] = s.SessionID
	}
	if labels["projA"] == "" || labels["herdrproj"] == "" || labels["@gpu-node/ml"] == "" {
		t.Fatalf("unexpected sessions: %+v", labels)
	}
	if len(labels) != 3 {
		t.Fatalf("expected 3 sessions (sandbox filtered), got %+v", labels)
	}

	// 2. Rename herdr-app labeled block -> preserves herdr.space / herdr.tab labels!
	herdrSID := labels["herdrproj"]
	herdrBID := b.IDs.Rex("block", tHerdr)
	if err := rc.Call(ctx, "session.set_block_label", map[string]any{
		"session_id": herdrSID,
		"block_id":   herdrBID,
		"label":      "renamed-pane",
	}, nil); err != nil {
		t.Fatal(err)
	}
	snapH, _ := fs.TerminalSnapshot(tHerdr)
	if snapH.Labels["herdr.space"] != "sp1" || snapH.Labels["herdr.tab"] != "tab1" || snapH.Labels["rex.label"] != "renamed-pane" {
		t.Fatalf("herdr labels corrupted after Rex rename: %+v", snapH.Labels)
	}

	// 3. Split wild root t1 via session.new_split:
	//    - window_id must stay identical before/after split AND after closing t1!
	//    - split sibling must have NoParent & NoNotify (no cascade kill, no <hc> stdin injection!).
	projSID := labels["projA"]
	var viewBefore rex.View
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": projSID}, &struct {
		View *rex.View `json:"view"`
	}{View: &viewBefore}); err != nil {
		t.Fatal(err)
	}
	origWinID := viewBefore.Windows[0].WindowID
	t1BID := b.IDs.Rex("block", t1)

	var splitRes struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := rc.Call(ctx, "session.new_split", map[string]any{
		"session_id": projSID,
		"anchor_id":  t1BID,
		"direction":  "horizontal",
		"side":       "after",
		"ratio":      0.6,
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &splitRes); err != nil {
		t.Fatal(err)
	}
	if len(splitRes.BlockIDs) != 1 {
		t.Fatalf("split block_ids = %v", splitRes.BlockIDs)
	}
	t2BID := splitRes.BlockIDs[0]
	t2Addr, _ := b.IDs.Herdr(t2BID)

	// Resize pane and confirm custom ratio survives an hc status refresh!
	if err := rc.Call(ctx, "session.resize_pane", map[string]any{
		"session_id":      projSID,
		"direction":       "horizontal",
		"before_block_id": t1BID,
		"after_block_id":  t2BID,
		"ratio":           0.72,
	}, nil); err != nil {
		t.Fatal(err)
	}
	fs.UpdateTerminal(t1, func(t *hc.Terminal) { t.Status = "working" })
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var viewAfter rex.View
	if err := rc.Call(ctx, "session.view", map[string]any{"session_id": projSID}, &viewAfter); err != nil {
		t.Fatal(err)
	}
	if viewAfter.Windows[0].WindowID != origWinID {
		t.Fatalf("window_id changed after split: %s -> %s", origWinID, viewAfter.Windows[0].WindowID)
	}
	if viewAfter.Windows[0].Layers[0].Layout.Split.Ratio != 0.72 {
		t.Fatalf("split ratio = %v, want 0.72", viewAfter.Windows[0].Layers[0].Layout.Split.Ratio)
	}

	// 4. Data stream (rex.data.terminal.v1) + multi-viewer + instant input + real exit code.
	stream1, err := rc.Terminal(ctx, projSID, t1BID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream1.Close()

	var gotOut bytes.Buffer
	gotResize := false
	readUntil := func(ds *rexcli.Stream, needle string) {
		t.Helper()
		for range 40 {
			parts, err := ds.Read(ctx)
			if err != nil {
				t.Fatalf("stream read waiting for %q: %v (so far %q)", needle, err, gotOut.String())
			}
			for _, part := range parts {
				if part.Type == "resize" {
					gotResize = true
				}
				if len(part.Output) > 0 {
					gotOut.Write(part.Output)
				}
			}
			if strings.Contains(gotOut.String(), needle) {
				return
			}
		}
		t.Fatalf("never saw %q in %q", needle, gotOut.String())
	}
	readUntil(stream1, "PROMPT-T1>")
	if !gotResize || !strings.Contains(gotOut.String(), "old-line-1") {
		t.Fatalf("expected resize APC and history in stream1, resize=%v out=%q", gotResize, gotOut.String())
	}

	// Second concurrent viewer joins without resizing viewer 1 and receives full first paint.
	stream2, err := rc.Terminal(ctx, projSID, t1BID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream2.Close()
	var gotOut2 bytes.Buffer
	for range 20 {
		parts, err := stream2.Read(ctx)
		if err != nil {
			t.Fatalf("stream2 read: %v", err)
		}
		for _, part := range parts {
			gotOut2.Write(part.Output)
		}
		if strings.Contains(gotOut2.String(), "PROMPT-T1>") {
			break
		}
	}
	if !strings.Contains(gotOut2.String(), "PROMPT-T1>") {
		t.Fatalf("viewer 2 missed first paint: %q", gotOut2.String())
	}

	// Instant interactive write + key event arrive at hc immediately (0 ms delay).
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": projSID,
		"block_id":   t1BID,
		"method":     "write",
		"args":       map[string]any{"data": "ls -la"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "block.event", map[string]any{
		"session_id": projSID,
		"block_id":   t1BID,
		"event":      map[string]any{"type": "key", "payload": map[string]any{"key": "enter"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if !hc.DrainUntil(time.Second, func() bool { return string(fs.Input(t1)) == "ls -la\r" }) {
		t.Fatalf("t1 input = %q, want 'ls -la\\r'", string(fs.Input(t1)))
	}

	// Closing t1 (with real exit code 42) must NOT kill split sibling t2 and must keep window_id stable!
	fs.ExitTerminal(t1, 42, "")
	gotExit42 := false
	for range 20 {
		parts, err := stream1.Read(ctx)
		if err != nil {
			break
		}
		for _, part := range parts {
			if part.Type == "child_exited" && strings.Contains(string(part.Message), `"exit_code":42`) {
				gotExit42 = true
			}
		}
		if gotExit42 {
			break
		}
	}
	if !gotExit42 {
		t.Fatal("expected ChildExited with real exit_code 42 on stream1")
	}
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if snap2, ok := fs.TerminalSnapshot(t2Addr); !ok || snap2.State != "live" {
		t.Fatalf("split sibling t2 should survive closing anchor t1, got %+v", snap2)
	}
	var viewSurvive rex.View
	if err := rc.Call(ctx, "session.view", map[string]any{"session_id": projSID}, &viewSurvive); err != nil {
		t.Fatal(err)
	}
	if len(viewSurvive.Windows) != 1 || viewSurvive.Windows[0].WindowID != origWinID {
		t.Fatalf("window_id changed after closing anchor t1: got %+v, want %s", viewSurvive.Windows, origWinID)
	}

	// 5. OSC 7501 status change -> program_status + desktop_notification.
	nowMS := time.Now().UnixMilli()
	fs.UpdateTerminal(t2Addr, func(t *hc.Terminal) {
		t.Status = "blocked"
		t.StatusMS = &nowMS
	})
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var progStatus struct {
		Records []struct {
			State string `json:"state"`
		} `json:"records"`
	}
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": projSID,
		"block_id":   t2BID,
		"method":     "program_status",
	}, &progStatus); err != nil {
		t.Fatal(err)
	}
	if len(progStatus.Records) != 1 || progStatus.Records[0].State != "blocked" {
		t.Fatalf("program_status = %+v, want blocked", progStatus.Records)
	}

	// 6. Remote session.create with "@gpu-node/exp" routes terminal.run to on="gpu-node".
	var createRes struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := rc.Call(ctx, "session.create", map[string]any{"label": "@gpu-node/exp"}, &createRes); err != nil {
		t.Fatal(err)
	}
	newRemoteAddr, _ := b.IDs.Herdr(createRes.InitialWindows[0].BlockIDs[0])
	if !strings.HasPrefix(newRemoteAddr, "gpu-node/") {
		t.Fatalf("created remote terminal = %q, want gpu-node/ prefix", newRemoteAddr)
	}

	// 7. Remote upload_begin uses hc terminal.put and pastes remote path!
	gpuSID := labels["@gpu-node/ml"]
	gpuBID := b.IDs.Rex("block", tGPU)
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": gpuSID}, nil); err != nil {
		t.Fatal(err)
	}
	upRef := "upload:" + uuid.NewString()
	var upRes struct {
		Ticket string `json:"ticket"`
	}
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": gpuSID,
		"block_id":   gpuBID,
		"method":     "upload_begin",
		"args": map[string]any{
			"ref":  upRef,
			"name": "shot.png",
			"size": 7,
		},
	}, &upRes); err != nil {
		t.Fatal(err)
	}
	rawTick, err := base64.RawURLEncoding.DecodeString(upRes.Ticket)
	if err != nil || len(rawTick) != 16 {
		t.Fatalf("bad upload ticket %q: %v", upRes.Ticket, err)
	}
	upWS, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataBytesProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := upWS.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(rawTick))); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := upWS.Read(ctx); err != nil {
		t.Fatal(err)
	} else if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatalf("unexpected upload handshake: %x", msg)
	}
	if err := upWS.Write(ctx, websocket.MessageBinary, []byte("PNG-123")); err != nil {
		t.Fatal(err)
	}
	_, _, _ = upWS.Read(ctx) // wait for server normal close after store
	_ = upWS.CloseNow()
	if !hc.DrainUntil(time.Second, func() bool {
		return strings.Contains(string(fs.Input(tGPU)), "/remote/gpu-node/")
	}) {
		t.Fatalf("expected remote put path pasted into %s, got %q", tGPU, string(fs.Input(tGPU)))
	}
}

func TestBridgeFloatingLayersSwapDocPersistenceAndHostIDs(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(hc.Machine{Name: "gpu", Connected: true})
	t1 := fs.AddTerminal(hc.Terminal{Name: "root", CWD: "/tmp/app"})
	t2 := fs.AddTerminal(hc.Terminal{Name: "child", CWD: "/tmp/app", Parent: t1})

	c := hc.NewSocketClient(fs.Socket())
	defer c.Close()

	// Scoped bridges must produce distinct HostIDs so Rex.app never merges them.
	bLocal := New(c, fs.CoreID(), "local")
	bGPU := New(c, fs.CoreID(), "gpu")
	defer bGPU.Close()
	if bLocal.IDs.HostID == bGPU.IDs.HostID {
		t.Fatalf("HostIDs collided: %s", bLocal.IDs.HostID)
	}

	ts := httptest.NewServer(bLocal.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := bLocal.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	var ls struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := rc.Call(ctx, "session.list", nil, &ls); err != nil || len(ls.Sessions) != 1 {
		t.Fatalf("session.list = %+v, %v", ls, err)
	}
	sid := ls.Sessions[0].SessionID
	b1 := bLocal.IDs.Rex("block", t1)
	b2 := bLocal.IDs.Rex("block", t2)

	// Swap blocks, resize split to 0.65, float b2, minimize it, and persist to hc doc.
	if err := rc.Call(ctx, "session.resize_pane", map[string]any{
		"session_id": sid, "direction": "horizontal", "before_block_id": b1, "after_block_id": b2, "ratio": 0.65,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": b2,
	}, nil); err != nil {
		t.Fatal(err)
	}
	var flRes struct {
		LayerID string `json:"layer_id"`
	}
	if err := rc.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": []float64{0.1, 0.1, 0.8, 0.8},
	}, &flRes); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": flRes.LayerID, "state": "minimized",
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Flush persisted layout doc and spin up a fresh bridge simulating restart.
	bLocal.flushLayoutDoc(ctx)
	bLocal.Close()

	bReload := New(c, fs.CoreID(), "local")
	defer bReload.Close()
	if err := bReload.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := bReload.view(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Windows) != 1 || len(v.Windows[0].Layers) != 2 || v.Windows[0].Layers[1].State != "minimized" {
		t.Fatalf("expected persisted minimized floating layer after restart, got %+v", v.Windows)
	}
}
