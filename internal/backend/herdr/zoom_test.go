package herdr

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

func strPtrEq(p *string, want string) bool {
	if want == "" {
		return p == nil
	}
	return p != nil && *p == want
}

func TestDualZoomAndBootstrap(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
		s.addTab("w1", "w1:t2", "w1:p4")
	})

	b := registered(f.api)
	b.Srv.Data = func(ctx context.Context, caller *rexsvr.Client, req rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, stream *rexsvr.DataStream) {}, nil
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)

	sid := b.IDs.Rex("session", "w1")
	w1 := b.IDs.Rex("window", "w1:t1")
	w2 := b.IDs.Rex("window", "w1:t2")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	b4 := b.IDs.Rex("block", "w1:p4")

	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	getWin := func(wid string) rex.Window {
		t.Helper()
		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		for _, w := range v.Windows {
			if w.WindowID == wid {
				return w
			}
		}
		t.Fatalf("window %s not found in view", wid)
		return rex.Window{}
	}

	// 1. Float b3 so w1:t1 has tiled [b1, b2] and floating [b3].
	var flRes struct {
		LayerID string `json:"layer_id"`
	}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.5, 0.5},
	}, &flRes)
	// Return focus to b1.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil)

	// 2. Mutual exclusion: block_id + window_id -> bad_request.
	var re *rex.Error
	if err := c.Call(t.Context(), "session.zoom_block", map[string]any{
		"session_id": sid, "block_id": b1, "window_id": w1, "zoom": true,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("zoom_block with both block_id and window_id: err=%v, want bad_request", err)
	}

	// 3. Tiled zoom on b1 sets both tiled_zoomed_block_id and zoomed_block_id.
	var z1 struct {
		BlockID  string `json:"block_id"`
		Zoomed   bool   `json:"zoomed"`
		Revision int    `json:"revision"`
	}
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, &z1)
	if !z1.Zoomed || z1.BlockID != b1 {
		t.Fatalf("zoom b1 = %+v", z1)
	}
	win := getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, b1) || !strPtrEq(win.ZoomedBlockID, b1) {
		t.Fatalf("after tiled zoom: tiled=%v zoomed=%v, want both %s", win.TiledZoomedBlockID, win.ZoomedBlockID, b1)
	}

	// No-op zoom: true on already zoomed block preserves revision.
	var zNoop struct {
		Revision int `json:"revision"`
	}
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, &zNoop)
	if zNoop.Revision != z1.Revision {
		t.Fatalf("no-op zoom bumped revision %d -> %d", z1.Revision, zNoop.Revision)
	}

	// 4. Focusing floating b3 preserves tiled_zoomed_block_id=b1 while zoomed_block_id becomes nil.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil)
	win = getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, b1) || !strPtrEq(win.ZoomedBlockID, "") {
		t.Fatalf("after focusing float b3: tiled=%v zoomed=%v, want tiled=%s zoomed=nil", win.TiledZoomedBlockID, win.ZoomedBlockID, b1)
	}

	// Bootstrap tickets when tiled b1 is zoomed and floating b3 is visible (not zoomed): should include b1 and b3, skip b2.
	req := map[string]any{"creator_name": rex.TerminalCreator, "data_ref_id": "terminal", "subprotocol": rex.DataProtocol}
	var boot1 struct {
		Tickets []backend.SessionBootstrapResultDataTicket `json:"data_tickets"`
	}
	call(t, c, "session.bootstrap", map[string]any{
		"event_scope":        "session",
		"attach_session_ids": []string{sid},
		"data_tickets":       []any{req},
	}, &boot1)
	gotBlocks := map[string]bool{}
	for _, tk := range boot1.Tickets {
		gotBlocks[tk.BlockID] = true
	}
	if !gotBlocks[b1] || !gotBlocks[b3] || gotBlocks[b2] {
		t.Fatalf("bootstrap tickets (tiled zoom + visible float) = %v, want b1 & b3 only", gotBlocks)
	}

	// 5. Zooming floating b3 sets zoomed_block_id=b3 while keeping tiled_zoomed_block_id=b1.
	var zf struct {
		Zoomed bool `json:"zoomed"`
	}
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, &zf)
	if !zf.Zoomed {
		t.Fatal("expected floating b3 to zoom")
	}
	win = getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, b1) || !strPtrEq(win.ZoomedBlockID, b3) {
		t.Fatalf("after floating zoom: tiled=%v zoomed=%v, want tiled=%s zoomed=%s", win.TiledZoomedBlockID, win.ZoomedBlockID, b1, b3)
	}

	// Bootstrap tickets when floating b3 is zoomed: only b3 is visible on w1:t1.
	var boot2 struct {
		Tickets []backend.SessionBootstrapResultDataTicket `json:"data_tickets"`
	}
	call(t, c, "session.bootstrap", map[string]any{
		"event_scope":        "session",
		"attach_session_ids": []string{sid},
		"data_tickets":       []any{req},
	}, &boot2)
	gotBlocks = map[string]bool{}
	for _, tk := range boot2.Tickets {
		gotBlocks[tk.BlockID] = true
	}
	if !gotBlocks[b3] || gotBlocks[b1] || gotBlocks[b2] {
		t.Fatalf("bootstrap tickets (floating zoom) = %v, want b3 only", gotBlocks)
	}

	// Minimize b3 -> bootstrap should skip minimized floating layer and show tiled zoomed b1.
	call(t, c, "session.set_layer_state", map[string]any{
		"session_id": sid, "window_id": w1, "layer_id": flRes.LayerID, "state": "minimized",
	}, nil)
	var boot3 struct {
		Tickets []backend.SessionBootstrapResultDataTicket `json:"data_tickets"`
	}
	call(t, c, "session.bootstrap", map[string]any{
		"event_scope":        "session",
		"attach_session_ids": []string{sid},
		"data_tickets":       []any{req},
	}, &boot3)
	gotBlocks = map[string]bool{}
	for _, tk := range boot3.Tickets {
		gotBlocks[tk.BlockID] = true
	}
	if !gotBlocks[b1] || gotBlocks[b3] || gotBlocks[b2] {
		t.Fatalf("bootstrap tickets (minimized float) = %v, want b1 only", gotBlocks)
	}

	// 6. Focus back to tiled b1 -> re-enables Herdr zoom and restores zoomed_block_id == tiled_zoomed_block_id == b1.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil)
	win = getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, b1) || !strPtrEq(win.ZoomedBlockID, b1) {
		t.Fatalf("after returning to b1: tiled=%v zoomed=%v, want both %s", win.TiledZoomedBlockID, win.ZoomedBlockID, b1)
	}

	// 7. Focus floating b3 then focus DIFFERENT tiled block b2 -> ends tiled zoom.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil)
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil)
	win = getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, "") || !strPtrEq(win.ZoomedBlockID, "") {
		t.Fatalf("after focusing different tiled b2: tiled=%v zoomed=%v, want both nil", win.TiledZoomedBlockID, win.ZoomedBlockID)
	}

	// 8. Zoom b2 then float b2 itself -> ends tiled zoom.
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b2, "zoom": true}, nil)
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": []float64{0.2, 0.2, 0.4, 0.4},
	}, nil)
	win = getWin(w1)
	if !strPtrEq(win.TiledZoomedBlockID, "") || !strPtrEq(win.ZoomedBlockID, "") {
		t.Fatalf("after floating zoomed b2: tiled=%v zoomed=%v, want both nil", win.TiledZoomedBlockID, win.ZoomedBlockID)
	}

	// 9. session.zoom_block with block_id on an inactive window activates that window and zooms it.
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b4, "zoom": true}, nil)
	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if !strPtrEq(v.ActiveWindowID, w2) {
		t.Fatalf("active_window_id = %v, want %s", v.ActiveWindowID, w2)
	}
	win2 := getWin(w2)
	if !strPtrEq(win2.TiledZoomedBlockID, b4) || !strPtrEq(win2.ZoomedBlockID, b4) {
		t.Fatalf("after zooming inactive window b4: tiled=%v zoomed=%v, want both %s", win2.TiledZoomedBlockID, win2.ZoomedBlockID, b4)
	}
}

func TestDualZoomEdgeCasesAndReadOnlyView(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3", "w1:p4")
	})

	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	w1 := b.IDs.Rex("window", "w1:t1")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	b4 := b.IDs.Rex("block", "w1:p4")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	getWin := func() rex.Window {
		t.Helper()
		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		return v.Windows[0]
	}

	// Float b3 and b4; tiled panes are [b1, b2].
	var fl3, fl4 struct {
		LayerID string `json:"layer_id"`
	}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl3)
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b4, "bounds": []float64{0.2, 0.2, 0.4, 0.4},
	}, &fl4)

	// 1. Zoom b1 ON, then call session.zoom_block on b2 with omitted zoom -> must toggle b2 ON.
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, nil)
	var z2 struct {
		BlockID string `json:"block_id"`
		Zoomed  bool   `json:"zoomed"`
	}
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b2}, &z2)
	if !z2.Zoomed || z2.BlockID != b2 {
		t.Fatalf("omitted zoom on 2nd tiled block b2 = %+v, want zoomed=true", z2)
	}
	win := getWin()
	if !strPtrEq(win.TiledZoomedBlockID, b2) || !strPtrEq(win.ZoomedBlockID, b2) {
		t.Fatalf("after zoom toggle to b2: tiled=%v zoomed=%v, want %s", win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}

	// 2. Focus float b3, then minimize b3 -> focus must return to 2nd tiled block b2 (NOT b1) and stay zoomed.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil)
	call(t, c, "session.set_layer_state", map[string]any{
		"session_id": sid, "window_id": w1, "layer_id": fl3.LayerID, "state": "minimized",
	}, nil)
	win = getWin()
	if !strPtrEq(win.FocusedBlockID, b2) || !strPtrEq(win.TiledZoomedBlockID, b2) || !strPtrEq(win.ZoomedBlockID, b2) {
		t.Fatalf("after minimizing b3: focused=%v tiled=%v zoomed=%v, want all %s",
			win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}

	// 3. Focus float b4, then close float b4 via close_layer -> focus returns to zoomed b2 (NOT b1).
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b4}, nil)
	call(t, c, "session.close_layer", map[string]any{
		"session_id": sid, "layer_id": fl4.LayerID,
	}, nil)
	win = getWin()
	if !strPtrEq(win.FocusedBlockID, b2) || !strPtrEq(win.TiledZoomedBlockID, b2) || !strPtrEq(win.ZoomedBlockID, b2) {
		t.Fatalf("after closing float b4: focused=%v tiled=%v zoomed=%v, want all %s",
			win.FocusedBlockID, win.TiledZoomedBlockID, win.ZoomedBlockID, b2)
	}

	// 4. Read-only session.view must never mutate zoom tables even when layout transiently disagrees.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil)
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, nil)
	f.edit(func(s *fakeState) {
		// Simulate Herdr layout reporting tiled p1 unzoomed without running Refresh yet.
		s.layouts["w1:t1"].Focused = "w1:p1"
		s.layouts["w1:t1"].Zoomed = false
	})
	_ = getWin()
	b.mu.Lock()
	tzAfter := b.tiledZoom["w1:t1"]
	fzAfter := b.floatZoom["w1:t1"]
	fromAfter := b.zoomedFromFloat["w1:t1"]
	b.mu.Unlock()
	if tzAfter != "w1:p2" || fzAfter != "w1:p3" || !fromAfter {
		t.Fatalf("session.view mutated zoom maps: tiledZoom=%q floatZoom=%q zoomedFromFloat=%v", tzAfter, fzAfter, fromAfter)
	}
	// Restore fakeHerdr layout and test auto-unminimize on closing last visible tiled panes.
	f.edit(func(s *fakeState) {
		s.layouts["w1:t1"].Focused = "w1:p2"
		s.layouts["w1:t1"].Zoomed = true
	})
	call(t, c, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl3.LayerID, "state": "minimized",
	}, nil)
	call(t, c, "block.close", map[string]any{"session_id": sid, "block_id": b1}, nil)
	call(t, c, "block.close", map[string]any{"session_id": sid, "block_id": b2}, nil)
	win = getWin()
	if len(win.Layers) != 2 || win.Layers[1].State == "minimized" {
		t.Fatalf("after closing last tiled panes, remaining float should auto-unminimize: %+v", win.Layers)
	}
}

func TestCloseBlockDoesNotLeaveFocusOnMinimizedFloat(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	// Float and minimize the first pane (w1:p1) so Herdr's pane.close fallback picks w1:p1.
	var fl struct {
		LayerID string `json:"layer_id"`
	}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b1, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl)
	call(t, c, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl.LayerID, "state": "minimized",
	}, nil)

	// Focus w1:p2 and close it while visible tiled w1:p3 remains.
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil)
	call(t, c, "block.close", map[string]any{"session_id": sid, "block_id": b2}, nil)

	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if v.Windows[0].FocusedBlockID == nil || *v.Windows[0].FocusedBlockID != b3 {
		t.Fatalf("focused_block_id after close = %v, want visible %s (not minimized %s)", v.Windows[0].FocusedBlockID, b3, b1)
	}
}

func dialSecondClient(t *testing.T, srv *httptest.Server) *client.Conn {
	t.Helper()
	conn, err := client.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}
