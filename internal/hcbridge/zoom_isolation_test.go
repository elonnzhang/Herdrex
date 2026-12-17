package hcbridge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/model"
	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func strPtrIs(p *string, want string) bool {
	if want == "" {
		return p == nil
	}
	return p != nil && *p == want
}

func TestDualZoomFloatingLayersAndFocusInvariants(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = true

	// Seed session with 2 windows:
	//   w1: 4 panes (t1, t2, t3, t4)
	//   w2: 1 pane  (t5)
	t1 := fs.AddTerminal(hc.Terminal{
		Address: "t1", ID: "t1", CWD: "/tmp/zoom",
		Labels: hc.Labels{"rex.session": "zoom", "rex.window": "w1"},
	})
	t2 := fs.AddTerminal(hc.Terminal{
		Address: "t2", ID: "t2", CWD: "/tmp/zoom",
		Labels: hc.Labels{"rex.session": "zoom", "rex.window": "w1"},
	})
	t3 := fs.AddTerminal(hc.Terminal{
		Address: "t3", ID: "t3", CWD: "/tmp/zoom",
		Labels: hc.Labels{"rex.session": "zoom", "rex.window": "w1"},
	})
	t4 := fs.AddTerminal(hc.Terminal{
		Address: "t4", ID: "t4", CWD: "/tmp/zoom",
		Labels: hc.Labels{"rex.session": "zoom", "rex.window": "w1"},
	})
	t5 := fs.AddTerminal(hc.Terminal{
		Address: "t5", ID: "t5", CWD: "/tmp/zoom",
		Labels: hc.Labels{"rex.session": "zoom", "rex.window": "w2"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	c, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "zoom-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	w := b.snapshot()
	sk := w.SessOf[t1]
	sid := b.IDs.Rex("session", sk)
	w1 := b.IDs.Rex("window", w.WinOf[t1])
	w2 := b.IDs.Rex("window", w.WinOf[t5])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)
	b3 := b.IDs.Rex("block", t3)
	b4 := b.IDs.Rex("block", t4)
	b5 := b.IDs.Rex("block", t5)

	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	getView := func() rex.View {
		t.Helper()
		var v rex.View
		if err := c.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	getWin := func(wid string) rex.Window {
		t.Helper()
		v := getView()
		for _, rw := range v.Windows {
			if rw.WindowID == wid {
				return rw
			}
		}
		t.Fatalf("window %s not found", wid)
		return rex.Window{}
	}

	// 1. Float b3 and b4 -> tiled [b1, b2], floats [b3, b4].
	var fl3, fl4 struct {
		LayerID string `json:"layer_id"`
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl3); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b4, "bounds": []float64{0.2, 0.2, 0.4, 0.4},
	}, &fl4); err != nil {
		t.Fatal(err)
	}

	// 2. Mutual exclusion: block_id + window_id -> 400 bad_request.
	var re *rex.Error
	if err := c.Call(ctx, "session.zoom_block", map[string]any{
		"session_id": sid, "block_id": b1, "window_id": w1, "zoom": true,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("zoom_block with block_id+window_id: err=%v, want bad_request(400)", err)
	}

	// 3. Tiled zoom b1 ON -> both TiledZoomedBlockID and ZoomedBlockID == b1.
	var z1 struct {
		BlockID  string `json:"block_id"`
		Zoomed   bool   `json:"zoomed"`
		Revision int    `json:"revision"`
	}
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, &z1); err != nil {
		t.Fatal(err)
	}
	if !z1.Zoomed || z1.BlockID != b1 {
		t.Fatalf("zoom b1 = %+v", z1)
	}
	win := getWin(w1)
	if !strPtrIs(win.TiledZoomedBlockID, b1) || !strPtrIs(win.ZoomedBlockID, b1) || !strPtrIs(win.FocusedBlockID, b1) {
		t.Fatalf("after tiled zoom b1: focused=%v tiled=%v zoomed=%v", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID)
	}

	// No-op zoom: true on already zoomed focused block preserves revision.
	var zNoop struct {
		Revision int `json:"revision"`
	}
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, &zNoop); err != nil {
		t.Fatal(err)
	}
	if zNoop.Revision != z1.Revision {
		t.Fatalf("no-op zoom bumped revision %d -> %d", z1.Revision, zNoop.Revision)
	}

	// 4. Omitted zoom on 2nd tiled block b2 toggles b2 ON (replacing b1).
	var z2 struct {
		BlockID string `json:"block_id"`
		Zoomed  bool   `json:"zoomed"`
	}
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b2}, &z2); err != nil {
		t.Fatal(err)
	}
	if !z2.Zoomed || z2.BlockID != b2 {
		t.Fatalf("zoom toggle b2 = %+v, want zoomed=true", z2)
	}
	win = getWin(w1)
	if !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, b2) {
		t.Fatalf("after toggle b2: tiled=%v zoomed=%v, want %s", win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}

	// 5. Focus floating b3 -> raises b3 to top of floats, preserves TiledZoomedBlockID=b2, sets ZoomedBlockID=nil!
	if err := c.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b3) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, "") {
		t.Fatalf("after focus float b3: focused=%v tiled=%v zoomed=%v", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID)
	}
	if gotTop := win.Layers[len(win.Layers)-1].LayerID; gotTop != fl3.LayerID {
		t.Fatalf("focus float b3 did not raise it to top: top=%s, want %s", gotTop, fl3.LayerID)
	}

	// 6. Zoom floating b3 -> sets ZoomedBlockID=b3 while keeping TiledZoomedBlockID=b2!
	var zf struct {
		BlockID string `json:"block_id"`
		Zoomed  bool   `json:"zoomed"`
	}
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, &zf); err != nil {
		t.Fatal(err)
	}
	if !zf.Zoomed || zf.BlockID != b3 {
		t.Fatalf("float zoom b3 = %+v", zf)
	}
	win = getWin(w1)
	if !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, b3) {
		t.Fatalf("after float zoom b3: tiled=%v zoomed=%v, want tiled=%s zoomed=%s", win.TiledZoomedBlockID, win.ZoomedBlockID, b2, b3)
	}

	// Verify FloatZoomAddr persists across clone + doc flush/reload.
	b.flushLayoutDoc(ctx)
	bReload := New(hc.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer bReload.Close()
	if err := bReload.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	vReload, err := bReload.view(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	var rwReload rex.Window
	for _, rw := range vReload.Windows {
		if rw.WindowID == w1 {
			rwReload = rw
		}
	}
	if !strPtrIs(rwReload.TiledZoomedBlockID, b2) || !strPtrIs(rwReload.ZoomedBlockID, b3) {
		t.Fatalf("reloaded dual zoom mismatch: tiled=%v zoomed=%v", rwReload.TiledZoomedBlockID, rwReload.ZoomedBlockID)
	}

	// 7. Focus cycling (focus_next_pane / focus_previous_pane) follows visibleOrder [b2, b4, b3],
	// clears FloatZoomAddr when leaving b3, raises b4, preserves TiledZoomedBlockID=b2, and never lands on hidden b1!
	if err := c.Call(ctx, "session.focus_previous_pane", map[string]any{"session_id": sid, "wrap": true}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b4) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, "") {
		t.Fatalf("after focus_previous_pane from b3: focused=%v tiled=%v zoomed=%v", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID)
	}
	if gotTop := win.Layers[len(win.Layers)-1].LayerID; gotTop != fl4.LayerID {
		t.Fatalf("focus_previous_pane did not raise float b4 to top: top=%s, want %s", gotTop, fl4.LayerID)
	}
	// b4 is now at the end of visibleOrder [b2, b3, b4]; focus_next_pane(wrap: true) wraps to zoomed tiled b2
	// (skipping hidden b1) and restores ZoomedBlockID == TiledZoomedBlockID == b2!
	if err := c.Call(ctx, "session.focus_next_pane", map[string]any{"session_id": sid, "wrap": true}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b2) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, b2) {
		t.Fatalf("after cycling back to b2: focused=%v tiled=%v zoomed=%v", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID)
	}

	// 8. Focus & zoom floating b3, then minimize b3 -> clears FloatZoomAddr and focuses zoomed b2 (NOT hidden b1)!
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl3.LayerID, "state": "minimized",
	}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b2) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, b2) {
		t.Fatalf("after minimizing zoomed float b3: focused=%v tiled=%v zoomed=%v, want all %s", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}
	// Focusing minimized b3 via focus_block unminimizes & raises it, without restoring stale FloatZoomAddr!
	if err := c.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b3) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, "") {
		t.Fatalf("after focusing minimized b3: focused=%v tiled=%v zoomed=%v", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID)
	}
	for _, ly := range win.Layers {
		if ly.LayerID == fl3.LayerID && ly.State == "minimized" {
			t.Fatal("focus_block did not unminimize floating layer b3")
		}
	}

	// 9. Close float b4 while focused -> focuses zoomed b2 (NOT hidden b1) and preserves TiledZoomedBlockID=b2.
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b4, "zoom": true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.close_layer", map[string]any{"session_id": sid, "layer_id": fl4.LayerID}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b2) || !strPtrIs(win.TiledZoomedBlockID, b2) || !strPtrIs(win.ZoomedBlockID, b2) {
		t.Fatalf("after close_layer b4: focused=%v tiled=%v zoomed=%v, want all %s", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}

	// 10. Focus directional move from zoomed b2 to b1 clears tiled zoom.
	if err := c.Call(ctx, "session.focus_direction", map[string]any{"session_id": sid, "direction": "left", "wrap": true}, nil); err != nil {
		t.Fatal(err)
	}
	win = getWin(w1)
	if !strPtrIs(win.FocusedBlockID, b1) || !strPtrIs(win.TiledZoomedBlockID, "") || !strPtrIs(win.ZoomedBlockID, "") {
		t.Fatalf("after focus_direction to b1: focused=%v tiled=%v zoomed=%v, want focused=%s zoom=nil", win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID, b1)
	}

	// 11. Zooming block on inactive window w2 activates w2 and zooms b5.
	if err := c.Call(ctx, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b5, "zoom": true}, nil); err != nil {
		t.Fatal(err)
	}
	v := getView()
	if !strPtrIs(v.ActiveWindowID, w2) {
		t.Fatalf("active_window_id = %v, want %s", v.ActiveWindowID, w2)
	}
	win2 := getWin(w2)
	if !strPtrIs(win2.TiledZoomedBlockID, b5) || !strPtrIs(win2.ZoomedBlockID, b5) {
		t.Fatalf("inactive window zoom b5: tiled=%v zoomed=%v", win2.TiledZoomedBlockID, win2.ZoomedBlockID)
	}
}

func TestCloseLayerKillFailureAndCloseFocusInvariants(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false

	t1 := fs.AddTerminal(hc.Terminal{
		Address: "c1", ID: "c1", CWD: "/tmp/closeinv",
		Labels: hc.Labels{"rex.session": "closeinv", "rex.window": "w1"},
	})
	t2 := fs.AddTerminal(hc.Terminal{
		Address: "c2", ID: "c2", CWD: "/tmp/closeinv",
		Labels: hc.Labels{"rex.session": "closeinv", "rex.window": "w1"},
	})
	t3 := fs.AddTerminal(hc.Terminal{
		Address: "c3", ID: "c3", CWD: "/tmp/closeinv",
		Labels: hc.Labels{"rex.session": "closeinv", "rex.window": "w1"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "close-inv"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	w := b.snapshot()
	sk := w.SessOf[t1]
	wk := w.WinOf[t1]
	sid := b.IDs.Rex("session", sk)
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)
	b3 := b.IDs.Rex("block", t3)

	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Float b1 and minimize it. Focus b2 and close b2 -> focus must land on visible b3 (never minimized b1).
	var fl1 struct {
		LayerID string `json:"layer_id"`
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b1, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl1); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl1.LayerID, "state": "minimized",
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "block.close", map[string]any{"session_id": sid, "block_id": b2}, nil); err != nil {
		t.Fatal(err)
	}
	var v rex.View
	if err := c.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
		t.Fatal(err)
	}
	if !strPtrIs(v.Windows[0].FocusedBlockID, b3) {
		t.Fatalf("after closing b2: focused=%v, want visible %s (not minimized %s)", v.Windows[0].FocusedBlockID, b3, b1)
	}

	// 2. Verify hCloseLayer calls HC.Kill BEFORE mutating ws.Floats:
	// Simulate a non-existent hc address in ws.Floats (with watching=true so current() uses cached world).
	b.watching.Store(true)
	b.mu.Lock()
	ws := b.wins[wk]
	ws.Floats = append(ws.Floats, model.Float{LayerID: "layer:ghost", PaneID: "nonexistent-hc-addr", Bounds: [4]float64{0.1, 0.1, 0.3, 0.3}})
	b.mu.Unlock()
	if err := c.Call(ctx, "session.close_layer", map[string]any{"session_id": sid, "layer_id": "layer:ghost"}, nil); err == nil {
		t.Fatal("expected close_layer on nonexistent hc terminal to fail")
	}
	b.mu.Lock()
	stillPresent := slices.ContainsFunc(b.wins[wk].Floats, func(f model.Float) bool { return f.LayerID == "layer:ghost" })
	b.wins[wk].Floats = slices.DeleteFunc(b.wins[wk].Floats, func(f model.Float) bool { return f.LayerID == "layer:ghost" })
	b.mu.Unlock()
	b.watching.Store(false)
	if !stillPresent {
		t.Fatal("hCloseLayer mutated ws.Floats before HC.Kill succeeded")
	}

	// 3. Closing the last visible tiled pane (b3) while b1 is minimized auto-unminimizes & focuses b1.
	if err := c.Call(ctx, "block.close", map[string]any{"session_id": sid, "block_id": b3}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
		t.Fatal(err)
	}
	if !strPtrIs(v.Windows[0].FocusedBlockID, b1) {
		t.Fatalf("after closing last visible tiled b3: focused=%v, want %s", v.Windows[0].FocusedBlockID, b1)
	}
	for _, ly := range v.Windows[0].Layers {
		if ly.State == "minimized" {
			t.Fatalf("expected no minimized layers remaining: %+v", v.Windows[0].Layers)
		}
	}
}

func TestReconcileAtFloatZoomAndMinimizedFocus(t *testing.T) {
	// 1. FloatZoomAddr cleared when minimized; Focused moved off minimized float when visible tiled exists.
	win := &ResolvedWindow{
		Key:     "w1",
		Primary: "a1",
		Blocks: []ResolvedBlock{
			{Addr: "a1"},
			{Addr: "a2"},
			{Addr: "a3"},
		},
	}
	ws := &windowState{
		Tree: &layoutNode{
			Direction: "horizontal", Ratio: 0.5,
			Before: &layoutNode{Addr: "a1"},
			After:  &layoutNode{Addr: "a2"},
		},
		Focused:       "a3",
		ZoomedAddr:    "a2",
		FloatZoomAddr: "a3",
		Floats: []model.Float{
			{LayerID: "l3", PaneID: "a3", Bounds: [4]float64{0.1, 0.1, 0.5, 0.5}, Minimized: true},
		},
	}
	ws.reconcile(win)
	if ws.FloatZoomAddr != "" {
		t.Fatalf("FloatZoomAddr = %q, want empty after minimized reconcile", ws.FloatZoomAddr)
	}
	if ws.Focused != "a2" {
		t.Fatalf("Focused = %q, want zoomed tiled a2 (not a1 or minimized a3)", ws.Focused)
	}

	// 2. afterCloseLocked with two minimized floats unminimizes the topmost one and focuses it.
	win2 := &ResolvedWindow{
		Key:     "w2",
		Primary: "t1",
		Blocks:  []ResolvedBlock{{Addr: "t1"}, {Addr: "f1"}, {Addr: "f2"}},
	}
	ws2 := &windowState{
		Tree:    &layoutNode{Addr: "t1"},
		Focused: "t1",
		Floats: []model.Float{
			{LayerID: "l1", PaneID: "f1", Minimized: true},
			{LayerID: "l2", PaneID: "f2", Minimized: true},
		},
	}
	ws2.afterCloseLocked(win2, "t1")
	if ws2.Focused != "f2" {
		t.Fatalf("afterCloseLocked focused = %q, want topmost float f2", ws2.Focused)
	}
	if ws2.Floats[1].Minimized || !ws2.Floats[0].Minimized {
		t.Fatalf("expected only topmost float f2 unminimized, got %+v", ws2.Floats)
	}
}

func TestCrossSessionMembershipAndDetachHelpers(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false

	// Two distinct sessions:
	//   s1: w1 with a1, a2
	//   s2: w2 with b1, b2
	a1 := fs.AddTerminal(hc.Terminal{
		Address: "a1", ID: "a1", CWD: "/tmp/s1",
		Labels: hc.Labels{"rex.session": "s1", "rex.window": "w1"},
	})
	a2 := fs.AddTerminal(hc.Terminal{
		Address: "a2", ID: "a2", CWD: "/tmp/s1",
		Labels: hc.Labels{"rex.session": "s1", "rex.window": "w1"},
	})
	b1 := fs.AddTerminal(hc.Terminal{
		Address: "b1", ID: "b1", CWD: "/tmp/s2",
		Labels: hc.Labels{"rex.session": "s2", "rex.window": "w2"},
	})
	b2 := fs.AddTerminal(hc.Terminal{
		Address: "b2", ID: "b2", CWD: "/tmp/s2",
		Labels: hc.Labels{"rex.session": "s2", "rex.window": "w2"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	c, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "iso-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	w := b.snapshot()
	sk1, sk2 := w.SessOf[a1], w.SessOf[b1]
	s1, s2 := b.IDs.Rex("session", sk1), b.IDs.Rex("session", sk2)
	w2 := b.IDs.Rex("window", w.WinOf[b1])
	bidA1, bidA2 := b.IDs.Rex("block", a1), b.IDs.Rex("block", a2)
	bidB1, bidB2 := b.IDs.Rex("block", b1), b.IDs.Rex("block", b2)

	// Disown before attach -> 400 bad_request.
	var re *rex.Error
	if err := c.Call(ctx, "session.disown_block", map[string]any{
		"session_id": s1, "block_ids": []string{bidA1},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("disown before attach: err=%v, want bad_request(400)", err)
	}

	// Attach to s1 only.
	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": s1}, nil); err != nil {
		t.Fatal(err)
	}

	// Cross-session block_id rejected with 404 not_found across all ops.
	crossNotFound := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"focus_block", "session.focus_block", map[string]any{"session_id": s1, "block_id": bidB1}},
		{"zoom_block", "session.zoom_block", map[string]any{"session_id": s1, "block_id": bidB1, "zoom": true}},
		{"set_block_label", "session.set_block_label", map[string]any{"session_id": s1, "block_id": bidB1, "label": "hack"}},
		{"float_block", "session.float_block", map[string]any{"session_id": s1, "block_id": bidB1}},
		{"new_split", "session.new_split", map[string]any{
			"session_id": s1, "anchor_id": bidB1, "direction": "horizontal", "side": "after",
			"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
		}},
		{"block.close", "block.close", map[string]any{"session_id": s1, "block_id": bidB1}},
		{"describe_block", "session.describe_block", map[string]any{"session_id": s1, "block_id": bidB1}},
		{"swap_blocks_first", "session.swap_blocks", map[string]any{"session_id": s1, "block_id": bidB1, "other_block_id": bidA1}},
		{"swap_blocks_second", "session.swap_blocks", map[string]any{"session_id": s1, "block_id": bidA1, "other_block_id": bidB1}},
		{"resize_pane_first", "session.resize_pane", map[string]any{"session_id": s1, "before_block_id": bidB1, "after_block_id": bidA2, "direction": "horizontal", "ratio": 0.5}},
		{"resize_pane_second", "session.resize_pane", map[string]any{"session_id": s1, "before_block_id": bidA1, "after_block_id": bidB2, "direction": "horizontal", "ratio": 0.5}},
		{"move_block", "session.move_block", map[string]any{"session_id": s1, "block_id": bidB1, "anchor_block_id": bidA1}},
		{"own_block", "session.own_block", map[string]any{"session_id": s1, "block_ids": []string{bidB1}}},
		{"upload_begin", "block.method", map[string]any{
			"session_id": s1, "block_id": bidB1, "method": "upload_begin",
			"args": map[string]any{"ref": "upload:" + uuid.NewString(), "name": "a.txt", "size": 4},
		}},
		{"close_window", "session.close_window", map[string]any{"session_id": s1, "window_id": w2}},
		{"set_window_label", "session.set_window_label", map[string]any{"session_id": s1, "window_id": w2, "label": "hack"}},
		{"focus_window", "session.focus_window", map[string]any{"session_id": s1, "window_id": w2}},
	}
	for _, tc := range crossNotFound {
		if err := c.Call(ctx, tc.method, tc.params, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
			t.Fatalf("%s cross-session: err=%v, want not_found(404)", tc.name, err)
		}
	}

	// Unknown session_id -> 404 session_not_found.
	if err := c.Call(ctx, "session.describe_block", map[string]any{
		"session_id": "session:nope", "block_id": bidA1,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeSessionNotFound || re.Status != 404 {
		t.Fatalf("describe_block unknown session: err=%v, want session_not_found(404)", err)
	}

	// dataSource cross-session block rejected with 404 not_found.
	if st, err := c.Terminal(ctx, s1, bidB1); err == nil {
		st.Close()
		t.Fatal("expected c.Terminal(s1, bidB1) cross-session dataSource to fail")
	} else if !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("dataSource cross-session: err=%v, want not_found(404)", err)
	}

	// session.disown_block with cross-session block -> 400 bad_request.
	if err := c.Call(ctx, "session.disown_block", map[string]any{
		"session_id": s1, "block_ids": []string{bidB1},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("disown_block cross-session: err=%v, want bad_request(400)", err)
	}

	// Attach to s2 as well to test releaseSession and dropSessionUploads.
	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": s2}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.own_block", map[string]any{"session_id": s1, "block_ids": []string{bidA1}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.own_block", map[string]any{"session_id": s2, "block_ids": []string{bidB1}}, nil); err != nil {
		t.Fatal(err)
	}
	clients := b.srv.Clients()
	if len(clients) != 1 {
		t.Fatalf("connected clients = %d, want 1", len(clients))
	}
	srvClient := clients[0]

	// Start pending upload batches in both s1 and s2.
	ref1 := "upload:" + uuid.NewString()
	ref2 := "upload:" + uuid.NewString()
	if err := c.Call(ctx, "block.method", map[string]any{
		"session_id": s1, "block_id": bidA1, "method": "upload_begin",
		"args": map[string]any{"ref": ref1, "name": "s1.txt", "size": 5},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "block.method", map[string]any{
		"session_id": s2, "block_id": bidB1, "method": "upload_begin",
		"args": map[string]any{"ref": ref2, "name": "s2.txt", "size": 5},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Test releaseSession(srvClient, s1): drops s1 ownership with reason="disown", preserves s2 ownership.
	b.releaseSession(srvClient, s1)
	if o := b.owner(bidA1); o != "" {
		t.Fatalf("after releaseSession(s1), owner(bidA1) = %q, want empty", o)
	}
	if o := b.owner(bidB1); o != srvClient.ID {
		t.Fatalf("after releaseSession(s1), owner(bidB1) = %q, want %q", o, srvClient.ID)
	}
	deadline := time.After(2 * time.Second)
	sawDisown := false
	for !sawDisown {
		select {
		case ev := <-c.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if json.Unmarshal(ev.Payload, &se) != nil || se.SessionID != s1 || se.Event.Type != "block_owner_changed" {
				continue
			}
			var p map[string]any
			if json.Unmarshal(se.Event.Payload, &p) != nil {
				continue
			}
			if p["reason"] == "disown" {
				if p["block_id"] != bidA1 || p["previous"] != srvClient.ID {
					t.Fatalf("unexpected block_owner_changed event: %+v", p)
				}
				sawDisown = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for block_owner_changed reason=disown from releaseSession")
		}
	}

	// Test dropSessionUploads(srvClient.ID, sk1): drops s1 batch only, keeps s2 batch intact.
	b.dropSessionUploads(srvClient.ID, sk1)
	b.upMu.Lock()
	_, hasU1 := b.uploads[ref1]
	u2, hasU2 := b.uploads[ref2]
	b.upMu.Unlock()
	if hasU1 {
		t.Fatal("dropSessionUploads did not drop s1 upload batch")
	}
	if !hasU2 || u2.sessKey != sk2 {
		t.Fatalf("dropSessionUploads unexpectedly dropped s2 batch: hasU2=%v u2=%+v", hasU2, u2)
	}
}
