package herdr

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Herdr's pane.swap focuses its source pane. Rex keeps focus on the block that
// had it, and leaves it alone when neither block had it, as the real server
// does.
func TestSwapKeepsFocus(t *testing.T) {
	// Like Herdr's, the snapshot has each tab's focused pane.
	const snapshot = `{"type":"session_snapshot","snapshot":{"workspaces":[{"workspace_id":"w1","active_tab_id":"w1:t1"}],` +
		`"tabs":[{"workspace_id":"w1","tab_id":"w1:t1"}],"panes":[` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"},` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p2"},` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p3"}],` +
		`"layouts":[{"workspace_id":"w1","tab_id":"w1:t1","focused_pane_id":%q}]}}`
	for _, tc := range []struct {
		focused string
		want    []herdrCall
	}{
		{"w1:p1", []herdrCall{{"pane.swap", map[string]any{"source_pane_id": "w1:p1", "target_pane_id": "w1:p2"}}}},
		{"w1:p2", []herdrCall{{"pane.swap", map[string]any{"source_pane_id": "w1:p2", "target_pane_id": "w1:p1"}}}},
		{"w1:p3", []herdrCall{
			{"pane.swap", map[string]any{"source_pane_id": "w1:p1", "target_pane_id": "w1:p2"}},
			{"pane.focus", map[string]any{"pane_id": "w1:p3"}},
		}},
	} {
		t.Run(tc.focused, func(t *testing.T) {
			f := newRecordHerdr(t, func(c herdrCall) string {
				switch c.Method {
				case "session.snapshot":
					return fmt.Sprintf(snapshot, tc.focused)
				case "layout.export":
					return fmt.Sprintf(`{"type":"layout_export","layout":{"focused_pane_id":%q,"root":{"type":"split","direction":"right","ratio":0.5,`+
						`"first":{"type":"pane","pane_id":"w1:p1"},"second":{"type":"split","direction":"down","ratio":0.5,`+
						`"first":{"type":"pane","pane_id":"w1:p2"},"second":{"type":"pane","pane_id":"w1:p3"}}}}}`, tc.focused)
				case "pane.get":
					return `{"type":"pane_info","pane":{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"}}`
				}
				return ""
			})
			b, conn := f.connect(t)
			session := b.IDs.Rex("session", "w1")
			if err := conn.Call(t.Context(), "session.view", map[string]any{"session_id": session}, nil); err != nil {
				t.Fatal(err)
			}
			f.inputs(0)
			err := conn.Call(t.Context(), "session.swap_blocks", map[string]any{
				"session_id": session, "block_id": b.IDs.Rex("block", "w1:p1"), "other_block_id": b.IDs.Rex("block", "w1:p2"),
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.inputs(0); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("focus %s: Herdr got %v, want %v", tc.focused, got, tc.want)
			}
		})
	}
}

// server.status reports when the bridge started, the same on every call, as
// the real server reports its own start.
func TestStatusStartedAt(t *testing.T) {
	f := newRecordHerdr(t, nil)
	b, conn := f.connect(t)
	var first, second struct {
		StartedAt string `json:"started_at"`
	}
	if err := conn.Call(t.Context(), "server.status", nil, &first); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := conn.Call(t.Context(), "server.status", nil, &second); err != nil {
		t.Fatal(err)
	}
	want := b.epoch.UTC().Format(time.RFC3339)
	if first.StartedAt != want || second.StartedAt != want {
		t.Errorf("started_at %q then %q, want %q", first.StartedAt, second.StartedAt, want)
	}
}

func findWindow(t *testing.T, v rex.View, wid string) rex.Window {
	t.Helper()
	for _, w := range v.Windows {
		if w.WindowID == wid {
			return w
		}
	}
	t.Fatalf("window %s not found in view %+v", wid, v.Windows)
	return rex.Window{}
}

func tiledBlockIDs(w rex.Window) []string {
	var out []string
	if len(w.Layers) == 0 {
		return nil
	}
	for _, b := range w.Layers[0].Blocks {
		out = append(out, b.BlockID)
	}
	return out
}

func floatLayerByID(w rex.Window, layerID string) (rex.Layer, bool) {
	for _, l := range w.Layers[1:] {
		if l.LayerID == layerID {
			return l, true
		}
	}
	return rex.Layer{}, false
}

// TestSwapTiledWithFloatingSameTab verifies that swapping a tiled block with a
// floating block in the same tab trades their layer slots (bounds, minimized
// state, z-order) and updates dual-zoom and focus invariants cleanly.
func TestSwapTiledWithFloatingSameTab(t *testing.T) {
	t.Run("basic_trade_layers_and_focus", func(t *testing.T) {
		for _, focusName := range []string{"w1:p1", "w1:p2", "w1:p3"} {
			t.Run("focus_"+focusName, func(t *testing.T) {
				f := newFakeHerdr(t)
				f.edit(func(s *fakeState) {
					s.addWorkspace("w1", "main")
					s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
				})
				b, c := newRexBridge(t, f)
				sid := b.IDs.Rex("session", "w1")
				w1 := b.IDs.Rex("window", "w1:t1")
				b1 := b.IDs.Rex("block", "w1:p1")
				b2 := b.IDs.Rex("block", "w1:p2")
				b3 := b.IDs.Rex("block", "w1:p3")
				wantFocus := b.IDs.Rex("block", focusName)
				call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

				var fl struct {
					LayerID string `json:"layer_id"`
				}
				wantBounds := [4]float64{0.1, 0.2, 0.5, 0.4}
				call(t, c, "session.float_block", map[string]any{
					"session_id": sid, "block_id": b3, "bounds": wantBounds[:],
				}, &fl)
				call(t, c, "session.focus_block", map[string]any{
					"session_id": sid, "block_id": wantFocus,
				}, nil)

				call(t, c, "session.swap_blocks", map[string]any{
					"session_id": sid, "block_id": b1, "other_block_id": b3,
				}, nil)

				if err := b.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				var v rex.View
				call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
				win := findWindow(t, v, w1)

				if len(win.Layers) != 2 {
					t.Fatalf("layers = %d, want 2 (1 tiled + 1 floating)", len(win.Layers))
				}
				flLayer, ok := floatLayerByID(win, fl.LayerID)
				if !ok {
					t.Fatalf("floating layer %s missing after swap: %+v", fl.LayerID, win.Layers)
				}
				if len(flLayer.Blocks) != 1 || flLayer.Blocks[0].BlockID != b1 {
					t.Errorf("floating layer blocks = %+v, want [%s]", flLayer.Blocks, b1)
				}
				if !reflect.DeepEqual(flLayer.Bounds, wantBounds) {
					t.Errorf("floating layer bounds = %v, want %v", flLayer.Bounds, wantBounds)
				}
				// b3 should take b1's tiled slot (Before side of the split with b2).
				layout := win.Layers[0].Layout
				if layout == nil || layout.Split == nil || layout.Split.Before == nil || layout.Split.After == nil {
					t.Fatalf("unexpected tiled layout after swap: %+v", layout)
				}
				if layout.Split.Before.BlockID != b3 || layout.Split.After.BlockID != b2 {
					t.Errorf("tiled layout leaves = (%s, %s), want (%s, %s)",
						layout.Split.Before.BlockID, layout.Split.After.BlockID, b3, b2)
				}
				if !strPtrEq(win.FocusedBlockID, wantFocus) {
					t.Errorf("focused_block_id = %v, want %s", win.FocusedBlockID, wantFocus)
				}
			})
		}
	})

	t.Run("tiled_zoomed_block_swapped_with_float_ends_zoom", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		b1 := b.IDs.Rex("block", "w1:p1")
		b3 := b.IDs.Rex("block", "w1:p3")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var fl struct {
			LayerID string `json:"layer_id"`
		}
		call(t, c, "session.float_block", map[string]any{
			"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
		}, &fl)
		call(t, c, "session.zoom_block", map[string]any{
			"session_id": sid, "block_id": b1, "zoom": true,
		}, nil)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b3,
		}, nil)

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		win := findWindow(t, v, w1)
		flLayer, ok := floatLayerByID(win, fl.LayerID)
		if !ok || len(flLayer.Blocks) != 1 || flLayer.Blocks[0].BlockID != b1 {
			t.Fatalf("floating layer %s = %+v, want block %s", fl.LayerID, flLayer, b1)
		}
		if !strPtrEq(win.TiledZoomedBlockID, "") || !strPtrEq(win.ZoomedBlockID, "") {
			t.Errorf("zoom after swapping tiled-zoomed with float: tiled=%v zoomed=%v, want both nil",
				win.TiledZoomedBlockID, win.ZoomedBlockID)
		}
		// Underlying Herdr tab must also be unzoomed.
		l, err := b.H.Layout(t.Context(), "w1:t1")
		if err != nil {
			t.Fatal(err)
		}
		if l.Zoomed {
			t.Errorf("herdr layout stayed zoomed after tiled-zoomed block swapped into floating layer")
		}
	})

	t.Run("float_zoomed_block_swapped_with_tiled_clears_zoom", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		b1 := b.IDs.Rex("block", "w1:p1")
		b2 := b.IDs.Rex("block", "w1:p2")
		b3 := b.IDs.Rex("block", "w1:p3")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var fl struct {
			LayerID string `json:"layer_id"`
		}
		call(t, c, "session.float_block", map[string]any{
			"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
		}, &fl)
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b2, "zoom": true}, nil)
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, nil)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b3, "other_block_id": b1,
		}, nil)

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		win := findWindow(t, v, w1)
		if !strPtrEq(win.FocusedBlockID, b3) {
			t.Errorf("focused_block_id = %v, want %s", win.FocusedBlockID, b3)
		}
		if !strPtrEq(win.TiledZoomedBlockID, "") || !strPtrEq(win.ZoomedBlockID, "") {
			t.Errorf("zoom after float-zoomed b3 became tiled: tiled=%v zoomed=%v, want both nil",
				win.TiledZoomedBlockID, win.ZoomedBlockID)
		}
		flLayer, ok := floatLayerByID(win, fl.LayerID)
		if !ok || len(flLayer.Blocks) != 1 || flLayer.Blocks[0].BlockID != b1 {
			t.Fatalf("floating layer %s = %+v, want block %s", fl.LayerID, flLayer, b1)
		}
	})

	t.Run("focused_tiled_swapped_with_minimized_float_keeps_focus_visible", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		b1 := b.IDs.Rex("block", "w1:p1")
		b3 := b.IDs.Rex("block", "w1:p3")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var fl struct {
			LayerID string `json:"layer_id"`
		}
		wantBounds := [4]float64{0.2, 0.2, 0.4, 0.4}
		call(t, c, "session.float_block", map[string]any{
			"session_id": sid, "block_id": b3, "bounds": wantBounds[:],
		}, &fl)
		call(t, c, "session.set_layer_state", map[string]any{
			"session_id": sid, "layer_id": fl.LayerID, "state": "minimized",
		}, nil)
		call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b3,
		}, nil)

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		win := findWindow(t, v, w1)
		flLayer, ok := floatLayerByID(win, fl.LayerID)
		if !ok || len(flLayer.Blocks) != 1 || flLayer.Blocks[0].BlockID != b1 {
			t.Fatalf("floating layer %s = %+v, want block %s", fl.LayerID, flLayer, b1)
		}
		if flLayer.State != "minimized" {
			t.Errorf("floating layer state = %q, want minimized", flLayer.State)
		}
		if !reflect.DeepEqual(flLayer.Bounds, wantBounds) {
			t.Errorf("floating layer bounds = %v, want %v", flLayer.Bounds, wantBounds)
		}
		// Focus must not remain on minimized b1; b3 took b1's visible tiled slot.
		if !strPtrEq(win.FocusedBlockID, b3) {
			t.Errorf("focused_block_id = %v, want visible %s (not minimized %s)", win.FocusedBlockID, b3, b1)
		}
	})
}

// TestSwapTwoFloats verifies float<->float swaps both within the same tab and
// across two tabs (multi-pane and single-pane), ensuring pruneFloats never
// drops either float and zoom/focus stay consistent.
func TestSwapTwoFloats(t *testing.T) {
	t.Run("same_tab_preserves_layers_bounds_and_dual_zoom", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		b1 := b.IDs.Rex("block", "w1:p1")
		b2 := b.IDs.Rex("block", "w1:p2")
		b3 := b.IDs.Rex("block", "w1:p3")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var fl2, fl3 struct {
			LayerID string `json:"layer_id"`
		}
		bounds2 := [4]float64{0.1, 0.1, 0.3, 0.3}
		bounds3 := [4]float64{0.5, 0.5, 0.4, 0.4}
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b2, "bounds": bounds2[:]}, &fl2)
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b3, "bounds": bounds3[:]}, &fl3)

		// Tiled-zoom b1, then float-zoom b2.
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, nil)
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b2, "zoom": true}, nil)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b2, "other_block_id": b3,
		}, nil)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		win := findWindow(t, v, w1)
		if len(win.Layers) != 3 {
			t.Fatalf("layers = %d, want 3 (1 tiled + 2 floating)", len(win.Layers))
		}
		l2, ok2 := floatLayerByID(win, fl2.LayerID)
		l3, ok3 := floatLayerByID(win, fl3.LayerID)
		if !ok2 || !ok3 {
			t.Fatalf("floating layers missing: ok2=%v ok3=%v layers=%+v", ok2, ok3, win.Layers)
		}
		if len(l2.Blocks) != 1 || l2.Blocks[0].BlockID != b3 || !reflect.DeepEqual(l2.Bounds, bounds2) {
			t.Errorf("layer %s = %+v, want block %s bounds %v", fl2.LayerID, l2, b3, bounds2)
		}
		if len(l3.Blocks) != 1 || l3.Blocks[0].BlockID != b2 || !reflect.DeepEqual(l3.Bounds, bounds3) {
			t.Errorf("layer %s = %+v, want block %s bounds %v", fl3.LayerID, l3, b2, bounds3)
		}
		if !strPtrEq(win.FocusedBlockID, b2) || !strPtrEq(win.ZoomedBlockID, b2) || !strPtrEq(win.TiledZoomedBlockID, b1) {
			t.Errorf("focus/zoom = (focused=%v zoomed=%v tiled=%v), want (%s, %s, %s)",
				win.FocusedBlockID, win.ZoomedBlockID, win.TiledZoomedBlockID, b2, b2, b1)
		}

		// Minimize fl2 (which currently holds b3), then swap focused float-zoomed b2
		// into the minimized layer fl2: floatZoom must clear and focus must move to b3.
		call(t, c, "session.set_layer_state", map[string]any{
			"session_id": sid, "layer_id": fl2.LayerID, "state": "minimized",
		}, nil)
		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b2, "other_block_id": b3,
		}, nil)
		var v2 rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v2)
		win = findWindow(t, v2, w1)
		l2, _ = floatLayerByID(win, fl2.LayerID)
		l3, _ = floatLayerByID(win, fl3.LayerID)
		if len(l2.Blocks) != 1 || l2.Blocks[0].BlockID != b2 || l2.State != "minimized" {
			t.Errorf("after swap with minimized: fl2 = %+v, want minimized %s", l2, b2)
		}
		if len(l3.Blocks) != 1 || l3.Blocks[0].BlockID != b3 || l3.State == "minimized" {
			t.Errorf("after swap with minimized: fl3 = %+v, want normal %s", l3, b3)
		}
		if !strPtrEq(win.FocusedBlockID, b3) || !strPtrEq(win.ZoomedBlockID, "") || !strPtrEq(win.TiledZoomedBlockID, b1) {
			t.Errorf("after swap with minimized: focused=%v zoomed=%v tiled=%v, want (%s, nil, %s)",
				win.FocusedBlockID, win.ZoomedBlockID, win.TiledZoomedBlockID, b3, b1)
		}
	})

	t.Run("cross_tab_multi_pane_preserves_floats_and_zoom", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
			s.addTab("w1", "w1:t2", "w1:p3", "w1:p4")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		w2 := b.IDs.Rex("window", "w1:t2")
		b1 := b.IDs.Rex("block", "w1:p1")
		b2 := b.IDs.Rex("block", "w1:p2")
		b3 := b.IDs.Rex("block", "w1:p3")
		b4 := b.IDs.Rex("block", "w1:p4")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var flA, flB struct {
			LayerID string `json:"layer_id"`
		}
		boundsA := [4]float64{0.1, 0.1, 0.4, 0.4}
		boundsB := [4]float64{0.5, 0.2, 0.3, 0.5}
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b2, "bounds": boundsA[:]}, &flA)
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b4, "bounds": boundsB[:]}, &flB)
		call(t, c, "session.set_layer_state", map[string]any{
			"session_id": sid, "layer_id": flB.LayerID, "state": "minimized",
		}, nil)
		// Tiled-zoom both tabs, leaving w1 active and focused on tiled b1.
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, nil)
		call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, nil)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b2, "other_block_id": b4,
		}, nil)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		if !strPtrEq(v.ActiveWindowID, w1) {
			t.Errorf("active_window_id = %v, want %s", v.ActiveWindowID, w1)
		}
		win1 := findWindow(t, v, w1)
		win2 := findWindow(t, v, w2)

		lA, okA := floatLayerByID(win1, flA.LayerID)
		if !okA || len(lA.Blocks) != 1 || lA.Blocks[0].BlockID != b4 || !reflect.DeepEqual(lA.Bounds, boundsA) || lA.State == "minimized" {
			t.Errorf("tab1 float layer %s = %+v (ok=%v), want block %s normal bounds %v", flA.LayerID, lA, okA, b4, boundsA)
		}
		lB, okB := floatLayerByID(win2, flB.LayerID)
		if !okB || len(lB.Blocks) != 1 || lB.Blocks[0].BlockID != b2 || !reflect.DeepEqual(lB.Bounds, boundsB) || lB.State != "minimized" {
			t.Errorf("tab2 float layer %s = %+v (ok=%v), want block %s minimized bounds %v", flB.LayerID, lB, okB, b2, boundsB)
		}
		if !strPtrEq(win1.TiledZoomedBlockID, b1) || !strPtrEq(win1.ZoomedBlockID, b1) {
			t.Errorf("tab1 zoom = (tiled=%v zoomed=%v), want both %s", win1.TiledZoomedBlockID, win1.ZoomedBlockID, b1)
		}
		if !strPtrEq(win2.TiledZoomedBlockID, b3) || !strPtrEq(win2.ZoomedBlockID, b3) {
			t.Errorf("tab2 zoom = (tiled=%v zoomed=%v), want both %s", win2.TiledZoomedBlockID, win2.ZoomedBlockID, b3)
		}
	})

	t.Run("cross_tab_single_pane_tabs_preserve_windows_and_floats", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1")
			s.addTab("w1", "w1:t2", "w1:p2")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		w2 := b.IDs.Rex("window", "w1:t2")
		b1 := b.IDs.Rex("block", "w1:p1")
		b2 := b.IDs.Rex("block", "w1:p2")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		var flA, flB struct {
			LayerID string `json:"layer_id"`
		}
		boundsA := [4]float64{0.1, 0.1, 0.4, 0.4}
		boundsB := [4]float64{0.4, 0.4, 0.5, 0.5}
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b1, "bounds": boundsA[:]}, &flA)
		call(t, c, "session.float_block", map[string]any{"session_id": sid, "block_id": b2, "bounds": boundsB[:]}, &flB)

		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b2,
		}, nil)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		if len(v.Windows) != 2 {
			t.Fatalf("windows = %d, want 2", len(v.Windows))
		}
		win1 := findWindow(t, v, w1)
		win2 := findWindow(t, v, w2)
		lA, okA := floatLayerByID(win1, flA.LayerID)
		lB, okB := floatLayerByID(win2, flB.LayerID)
		if !okA || len(lA.Blocks) != 1 || lA.Blocks[0].BlockID != b2 || !reflect.DeepEqual(lA.Bounds, boundsA) {
			t.Errorf("tab1 float layer = %+v (ok=%v), want %s bounds %v", lA, okA, b2, boundsA)
		}
		if !okB || len(lB.Blocks) != 1 || lB.Blocks[0].BlockID != b1 || !reflect.DeepEqual(lB.Bounds, boundsB) {
			t.Errorf("tab2 float layer = %+v (ok=%v), want %s bounds %v", lB, okB, b1, boundsB)
		}
	})

	t.Run("cross_tab_asymmetric_single_and_multi_pane", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "main")
			s.addTab("w1", "w1:t1", "w1:p1")
			s.addTab("w1", "w1:t2", "w1:p2", "w1:p3")
		})
		b, c := newRexBridge(t, f)
		sid := b.IDs.Rex("session", "w1")
		w1 := b.IDs.Rex("window", "w1:t1")
		w2 := b.IDs.Rex("window", "w1:t2")
		b1 := b.IDs.Rex("block", "w1:p1")
		b2 := b.IDs.Rex("block", "w1:p2")
		b3 := b.IDs.Rex("block", "w1:p3")
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

		// Self-swap must be a no-op with unchanged revision.
		var v0 rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v0)
		var selfRes struct {
			Revision int `json:"revision"`
		}
		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b1,
		}, &selfRes)
		if selfRes.Revision != v0.Revision {
			t.Errorf("self-swap revision = %d, want unchanged %d", selfRes.Revision, v0.Revision)
		}

		// 1-pane tab1 (b1) <-> 2-pane tab2 (b3, After child).
		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b3,
		}, nil)
		// Swap back in reverse argument order (2-pane tab2 first, 1-pane tab1 second).
		call(t, c, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": b3,
		}, nil)

		var v rex.View
		call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
		win1 := findWindow(t, v, w1)
		win2 := findWindow(t, v, w2)
		if got := tiledBlockIDs(win1); !reflect.DeepEqual(got, []string{b1}) {
			t.Errorf("tab1 tiled blocks after roundtrip = %v, want [%s]", got, b1)
		}
		layout2 := win2.Layers[0].Layout
		if layout2 == nil || layout2.Split == nil || layout2.Split.Before.BlockID != b2 || layout2.Split.After.BlockID != b3 {
			t.Errorf("tab2 layout after roundtrip = %+v, want split(%s, %s)", layout2, b2, b3)
		}
	})
}

// TestSwapFloatInTabAWithTiledInTabB verifies swapping a floating block in tab A
// with a tiled block in tab B: tab A's floating layer now holds tab B's block,
// tab B's tiled layout holds tab A's formerly floating block, and no orphaned
// float is pruned.
func TestSwapFloatInTabAWithTiledInTabB(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addTab("w1", "w1:t2", "w1:p3", "w1:p4")
		s.addWorkspace("w2", "other")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	b, c := newRexBridge(t, f)
	sid := b.IDs.Rex("session", "w1")
	w1 := b.IDs.Rex("window", "w1:t1")
	w2 := b.IDs.Rex("window", "w1:t2")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	b4 := b.IDs.Rex("block", "w1:p4")
	otherBlock := b.IDs.Rex("block", "w2:p1")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	// Cross-session swap must be rejected with not_found(404).
	var re *rex.Error
	if err := c.Call(t.Context(), "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": otherBlock,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("cross-session swap: err=%v, want not_found(404)", err)
	}

	var flA struct {
		LayerID string `json:"layer_id"`
	}
	boundsA := [4]float64{0.1, 0.2, 0.4, 0.5}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": boundsA[:],
	}, &flA)
	// Tiled-zoom b3 in tab2, then return active window to tab1 focused on b1.
	call(t, c, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b3, "zoom": true}, nil)
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil)

	call(t, c, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b2, "other_block_id": b3,
	}, nil)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if !strPtrEq(v.ActiveWindowID, w1) {
		t.Errorf("active_window_id = %v, want %s", v.ActiveWindowID, w1)
	}
	win1 := findWindow(t, v, w1)
	win2 := findWindow(t, v, w2)

	// Tab 1: tiled=[b1], floating flA=[b3].
	if got := tiledBlockIDs(win1); !reflect.DeepEqual(got, []string{b1}) {
		t.Errorf("tab1 tiled blocks = %v, want [%s]", got, b1)
	}
	lA, okA := floatLayerByID(win1, flA.LayerID)
	if !okA || len(lA.Blocks) != 1 || lA.Blocks[0].BlockID != b3 || !reflect.DeepEqual(lA.Bounds, boundsA) {
		t.Errorf("tab1 float layer %s = %+v (ok=%v), want block %s bounds %v", flA.LayerID, lA, okA, b3, boundsA)
	}
	// Tab 2: no floating layers, tiled layout has b2 before b4, and zoom ended because b3 left tab2.
	if len(win2.Layers) != 1 {
		t.Errorf("tab2 layers = %d, want 1 (tiled only)", len(win2.Layers))
	}
	layout2 := win2.Layers[0].Layout
	if layout2 == nil || layout2.Split == nil || layout2.Split.Before == nil || layout2.Split.After == nil {
		t.Fatalf("tab2 tiled layout = %+v, want split(b2, b4)", layout2)
	}
	if layout2.Split.Before.BlockID != b2 || layout2.Split.After.BlockID != b4 {
		t.Errorf("tab2 tiled layout leaves = (%s, %s), want (%s, %s)",
			layout2.Split.Before.BlockID, layout2.Split.After.BlockID, b2, b4)
	}
	if !strPtrEq(win2.TiledZoomedBlockID, "") || !strPtrEq(win2.ZoomedBlockID, "") {
		t.Errorf("tab2 zoom after zoomed b3 left = (tiled=%v zoomed=%v), want both nil",
			win2.TiledZoomedBlockID, win2.ZoomedBlockID)
	}
	if !strPtrEq(win2.FocusedBlockID, b2) {
		t.Errorf("tab2 focused_block_id = %v, want %s (replaced focused b3)", win2.FocusedBlockID, b2)
	}
}

// TestSwapConcurrentRefreshRaceFree stresses same-tab and cross-tab floating
// swaps concurrently with Refresh to verify race-freedom and that pruneFloats
// never drops an in-flight swapped float.
func TestSwapConcurrentRefreshRaceFree(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addTab("w1", "w1:t2", "w1:p3", "w1:p4")
	})
	b, c := newRexBridge(t, f)
	sid := b.IDs.Rex("session", "w1")
	w1 := b.IDs.Rex("window", "w1:t1")
	w2 := b.IDs.Rex("window", "w1:t2")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	b4 := b.IDs.Rex("block", "w1:p4")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	var fl1, fl2 struct {
		LayerID string `json:"layer_id"`
	}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl1)
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b4, "bounds": []float64{0.5, 0.5, 0.4, 0.4},
	}, &fl2)

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_ = b.Refresh(ctx)
			}
		}()
	}

	// Run repeated same-tab and cross-tab swaps, ending with an extra cross-tab
	// float swap so we also verify the final swapped placement.
	for range 10 {
		call(t, c, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b1, "other_block_id": b2}, nil)
		call(t, c, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b1, "other_block_id": b4}, nil)
		call(t, c, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b1, "other_block_id": b3}, nil)
		call(t, c, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b3, "other_block_id": b4}, nil)
	}
	cancel()
	wg.Wait()

	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	win1 := findWindow(t, v, w1)
	win2 := findWindow(t, v, w2)
	l1, ok1 := floatLayerByID(win1, fl1.LayerID)
	if !ok1 || len(l1.Blocks) != 1 {
		t.Fatalf("floating layer %s in tab1 was pruned during concurrent Refresh: %+v", fl1.LayerID, win1.Layers)
	}
	l2, ok2 := floatLayerByID(win2, fl2.LayerID)
	if !ok2 || len(l2.Blocks) != 1 {
		t.Fatalf("floating layer %s in tab2 was pruned during concurrent Refresh: %+v", fl2.LayerID, win2.Layers)
	}
	if len(tiledBlockIDs(win1)) != 1 || len(tiledBlockIDs(win2)) != 1 {
		t.Fatalf("expected 1 tiled block per tab after concurrent swaps, got tab1=%v tab2=%v",
			tiledBlockIDs(win1), tiledBlockIDs(win2))
	}
}
