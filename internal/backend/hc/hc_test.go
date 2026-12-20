package hc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func startTestBackend(t *testing.T, scope string) (*hcctl.FakeServer, *Backend, *httptest.Server) {
	t.Helper()
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })

	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })

	b := New(client, fs.CoreID(), scope)
	t.Cleanup(b.Close)

	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return fs, b, ts
}

func dialTestBackend(t *testing.T, b *Backend) (*rexcli.Conn, string) {
	t.Helper()
	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	c, err := rexcli.Dial(t.Context(), ts.URL, &rexcli.Options{Kind: "cli", Name: "rex-compat-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, ts.URL
}

func TestBackendEndToEndOpsStreamingStatusAndUploads(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	fs.AddMachine(hcctl.Machine{Name: "gpu-node", Connected: true})
	fs.AddMachine(hcctl.Machine{Name: "sandbox", Connected: true, Temporary: true})

	t1 := fs.AddTerminal(hcctl.Terminal{Name: "main", CWD: "/tmp/projA", Argv: []string{"zsh"}})
	fs.SetHistory(t1, []string{"old-line-1", "old-line-2"})
	fs.SetScreen(t1, []byte("PROMPT-T1> "))
	tHerdr := fs.AddTerminal(hcctl.Terminal{
		CWD:    "/tmp/herdrproj",
		Labels: hcctl.Labels{"herdr.space": "sp1", "herdr.tab": "tab1"},
	})
	tGPU := fs.AddTerminal(hcctl.Terminal{
		Address: "gpu-node/t8",
		Host:    "gpu-node",
		Name:    "train",
		CWD:     "/srv/ml",
	})
	_ = fs.AddTerminal(hcctl.Terminal{Address: "sandbox/t9", Host: "sandbox", CWD: "/tmp/sb"})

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

	// 1. session.bootstrap returns local projA, herdrproj, and @gpu-node/ml (excluding sandbox).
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

	// 2. Rename herdr-app labeled block preserves herdr.space / herdr.tab.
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

	// 3. Split wild root t1 via session.new_split: window_id stays stable.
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
	t2Addr, _ := b.IDs.Native(t2BID)

	if err := rc.Call(ctx, "session.resize_pane", map[string]any{
		"session_id":      projSID,
		"direction":       "horizontal",
		"before_block_id": t1BID,
		"after_block_id":  t2BID,
		"ratio":           0.72,
	}, nil); err != nil {
		t.Fatal(err)
	}
	fs.UpdateTerminal(t1, func(t *hcctl.Terminal) { t.Status = hcctl.Status{State: "working"} })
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

	// 4. Data stream + multi-viewer + instant input + real exit code.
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

	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": projSID, "block_id": t1BID, "method": "write", "args": map[string]any{"data": "ls -la"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "block.event", map[string]any{
		"session_id": projSID, "block_id": t1BID,
		"event": map[string]any{"type": "key", "payload": map[string]any{"key": "enter"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if !hcctl.DrainUntil(time.Second, func() bool { return string(fs.Input(t1)) == "ls -la\r" }) {
		t.Fatalf("t1 input = %q, want 'ls -la\\r'", string(fs.Input(t1)))
	}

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

	// 5. OSC 7501 status change -> program_status.
	nowMS := time.Now().UnixMilli()
	fs.UpdateTerminal(t2Addr, func(t *hcctl.Terminal) {
		t.Status = hcctl.Status{State: "blocked"}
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
		"session_id": projSID, "block_id": t2BID, "method": "program_status",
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
	newRemoteAddr, _ := b.IDs.Native(createRes.InitialWindows[0].BlockIDs[0])
	if !strings.HasPrefix(newRemoteAddr, "gpu-node/") {
		t.Fatalf("created remote terminal = %q, want gpu-node/ prefix", newRemoteAddr)
	}

	// 7. Remote upload_begin through Common -> FileSource -> hc terminal.put -> TerminalWrite paste.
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
		"session_id": gpuSID, "block_id": gpuBID, "method": "upload_begin",
		"args": map[string]any{"ref": upRef, "name": "shot.png", "size": 7},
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
	_, _, _ = upWS.Read(ctx)
	_ = upWS.CloseNow()
	if !hcctl.DrainUntil(time.Second, func() bool {
		return strings.Contains(string(fs.Input(tGPU)), "/remote/gpu-node/")
	}) {
		t.Fatalf("expected remote put path pasted into %s, got %q", tGPU, string(fs.Input(tGPU)))
	}
}

func TestBackendFloatingLayersSwapDocPersistenceAndHostIDs(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	t1 := fs.AddTerminal(hcctl.Terminal{Name: "root", CWD: "/tmp/app"})
	t2 := fs.AddTerminal(hcctl.Terminal{Name: "child", CWD: "/tmp/app", Parent: t1})

	c := hcctl.NewSocketClient(fs.Socket())
	defer c.Close()

	bLocal := New(c, fs.CoreID(), "local")
	bGPU := New(c, fs.CoreID(), "gpu")
	defer bGPU.Close()
	if bLocal.IDs.HostID == bGPU.IDs.HostID {
		t.Fatalf("HostIDs collided: %s", bLocal.IDs.HostID)
	}

	srv := server.New()
	if err := backend.Register(srv, bLocal); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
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
	if len(v.Windows) != 1 || len(v.Windows[0].Layers) != 2 || backend.Val(v.Windows[0].Layers[1].State) != "minimized" {
		t.Fatalf("expected persisted minimized floating layer after restart, got %+v", v.Windows)
	}
}

func TestCommonIntegrationOwnerResizeListDirUploadAndFocusReverse(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	fs, b, ts := startTestBackend(t, "")
	b.PersistDoc = false
	t1 := fs.AddTerminal(hcctl.Terminal{Name: "p1", CWD: dir, State: "live"})
	t2 := fs.AddTerminal(hcctl.Terminal{Name: "p2", CWD: dir, Parent: t1, State: "live"})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	w := b.snapshot()
	sid := b.IDs.Rex("session", w.SessOf[t1])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)

	c1, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "c2"})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	if err := c1.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c2.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Owner resize arbitration through Common + Sizer + OwnerWatcher.
	if err := c1.Call(ctx, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": b1, "method": "resize",
		"args": map[string]any{"columns": 120, "rows": 40, "cell_width_px": 9, "cell_height_px": 18},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Non-owner c2 requests 90x30: recorded as desired, does not override owner c1's 120x40.
	if err := c2.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": b1, "method": "resize",
		"args": map[string]any{"columns": 90, "rows": 30},
	}, nil); err != nil {
		t.Fatal(err)
	}
	var sz struct {
		Columns int    `json:"columns"`
		Rows    int    `json:"rows"`
		Owner   string `json:"owner"`
	}
	if err := c1.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": b1, "method": "size"}, &sz); err != nil {
		t.Fatal(err)
	}
	if sz.Columns != 120 || sz.Rows != 40 || sz.Owner != c1.Welcome.Client.ID {
		t.Fatalf("size under c1 = %+v, want 120x40 owned by %s", sz, c1.Welcome.Client.ID)
	}
	// c2 takes ownership -> Common applies c2's 90x30 and emits size_changed.
	if err := c2.Call(ctx, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}, "mode": "take"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c2.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": b1, "method": "size"}, &sz); err != nil {
		t.Fatal(err)
	}
	if sz.Columns != 90 || sz.Rows != 30 || sz.Owner != c2.Welcome.Client.ID {
		t.Fatalf("size after c2 take = %+v, want 90x30 owned by %s", sz, c2.Welcome.Client.ID)
	}
	// Verify view reports blocks[].owner via OwnerWatcher.
	var v rex.View
	if err := c2.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
		t.Fatal(err)
	}
	foundOwner := ""
	for _, blk := range v.Windows[0].Layers[0].Blocks {
		if blk.BlockID == b1 {
			foundOwner = blk.Owner
		}
	}
	if foundOwner != c2.Welcome.Client.ID {
		t.Fatalf("view owner for b1 = %q, want %q", foundOwner, c2.Welcome.Client.ID)
	}

	// 2. list_dir through Common + FileSource.
	var ld struct {
		Status  string `json:"status"`
		Entries []struct {
			Name string `json:"name"`
			File bool   `json:"file"`
		} `json:"entries"`
	}
	if err := c1.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": b1, "method": "list_dir", "args": map[string]any{"files": true},
	}, &ld); err != nil {
		t.Fatal(err)
	}
	if ld.Status != "ok" || len(ld.Entries) != 2 {
		t.Fatalf("list_dir = %+v, want status=ok with 2 entries", ld)
	}

	// 3. Local upload paste through Common -> localFiles.Store (HC.Put) -> TerminalWrite adaptive paste.
	// Without DECSET 2004, TerminalWrite unwraps Common's bracketed paste markers.
	upRef := "upload:" + uuid.NewString()
	var upRes struct {
		Ticket string `json:"ticket"`
	}
	if err := c1.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": b1, "method": "upload_begin",
		"args": map[string]any{"ref": upRef, "name": "note.txt", "size": 4},
	}, &upRes); err != nil {
		t.Fatal(err)
	}
	rawTick, _ := base64.RawURLEncoding.DecodeString(upRes.Ticket)
	upWS, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataBytesProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = upWS.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(rawTick)))
	_, _, _ = upWS.Read(ctx)
	_ = upWS.Write(ctx, websocket.MessageBinary, []byte("data"))
	_, _, _ = upWS.Read(ctx)
	_ = upWS.CloseNow()
	if !hcctl.DrainUntil(time.Second, func() bool {
		in := string(fs.Input(t1))
		return strings.Contains(in, "note.txt") && !strings.Contains(in, "\x1b[200~")
	}) {
		t.Fatalf("expected plain (non-bracketed) uploaded path pasted to t1, got %q", string(fs.Input(t1)))
	}

	// 4. focus_history.reverse across panes via Common.
	if err := c1.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil); err != nil {
		t.Fatal(err)
	}
	var rev struct {
		Reversed bool   `json:"reversed"`
		BlockID  string `json:"block_id"`
	}
	if err := c1.Call(ctx, "focus_history.reverse", map[string]any{"session_id": sid}, &rev); err != nil {
		t.Fatal(err)
	}
	if !rev.Reversed || rev.BlockID != b1 {
		t.Fatalf("focus_history.reverse = %+v, want reversed=true block_id=%s", rev, b1)
	}

	// Verify size_changed event arrived on c1 after c2 took ownership.
	deadline := time.After(2 * time.Second)
	sawSize := false
	for !sawSize {
		select {
		case ev := <-c1.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if json.Unmarshal(ev.Payload, &se) != nil || se.Event.Type != "block_event" {
				continue
			}
			var be rex.BlockEvent
			if json.Unmarshal(se.Event.Payload, &be) == nil && be.Name == "size_changed" {
				sawSize = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for size_changed event from Common")
		}
	}
}

func TestSpawnFallsBackWhenCWDMissing(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	fs.SetStrictCWD(true)
	c, _ := dialTestBackend(t, b)
	missing := filepath.Join(t.TempDir(), "gone")
	if err := c.Call(t.Context(), "session.create", map[string]any{
		"label": "dev",
		"initial_windows": []any{map[string]any{
			"layout": map[string]any{"block": map[string]any{
				"flavor":  rex.ShellFlavor,
				"options": map[string]any{"cwd": missing},
			}},
		}},
	}, nil); err != nil {
		t.Fatalf("session.create with a missing cwd: %v", err)
	}
	term, ok := fs.TerminalSnapshot("t1")
	if !ok || term.CWD == missing {
		t.Fatalf("terminal = %+v, %v; want one started without the missing cwd", term, ok)
	}
}
