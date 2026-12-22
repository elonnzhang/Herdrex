package tmux

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func windowByID(t *testing.T, v backend.View, wid string) backend.WindowInfo {
	t.Helper()
	for _, w := range v.Windows {
		if backend.Val(w.WindowID) == wid {
			return w
		}
	}
	t.Fatalf("window %s not found in view %+v", wid, v.Windows)
	return backend.WindowInfo{}
}

func tiledBlockIDs(w backend.WindowInfo) []string {
	var out []string
	for _, l := range w.Layers {
		if l.Kind == "tiled" {
			for _, b := range l.Blocks {
				out = append(out, *b.BlockID)
			}
		}
	}
	return out
}

func floatLayerByID(t *testing.T, w backend.WindowInfo, lid string) backend.LayerInfo {
	t.Helper()
	for _, l := range w.Layers {
		if l.Kind == "floating" && backend.Val(l.LayerID) == lid {
			return l
		}
	}
	t.Fatalf("floating layer %s not found in window %+v", lid, w.Layers)
	return backend.LayerInfo{}
}

func TestSwapBlocksCrossWindowTiled(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fake, "fake")
	sid := f.b.IDs.Rex("session", s.SessionID)
	w1ID := f.b.IDs.Rex("window", s.WindowID)
	b1 := f.b.IDs.Rex("block", s.PaneID)

	var ns backend.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": b1, "direction": "horizontal", "side": "after", "layout": block("b2"),
	}, &ns)
	b2 := ns.BlockIDs[0]

	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{
		"session_id": sid, "window_label": "w2", "layout": block("b3"),
	}, &nw)
	w2ID := *nw.WindowID
	b3 := nw.BlockIDs[0]

	// Zoom b1 in w1 before swapping across windows so zoom state is also verified.
	f.must(t, "session.zoom_block", map[string]any{"session_id": sid, "block_id": b1, "zoom": true}, nil)

	var res backend.SessionSwapBlocksResult
	f.must(t, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": b3,
	}, &res)

	v := f.view(t, sid)
	w1 := windowByID(t, v, w1ID)
	w2 := windowByID(t, v, w2ID)
	if got := tiledBlockIDs(w1); !slices.Equal(got, []string{b3, b2}) {
		t.Fatalf("w1 tiled blocks = %v, want [%s %s]", got, b3, b2)
	}
	if got := tiledBlockIDs(w2); !slices.Equal(got, []string{b1}) {
		t.Fatalf("w2 tiled blocks = %v, want [%s]", got, b1)
	}
	if backend.Val(w1.FocusedBlockID) != b3 {
		t.Errorf("w1 focused = %q, want %q", backend.Val(w1.FocusedBlockID), b3)
	}
	if backend.Val(w2.FocusedBlockID) != b1 {
		t.Errorf("w2 focused = %q, want %q", backend.Val(w2.FocusedBlockID), b1)
	}
	if w1.ZoomedBlockID != nil || w1.TiledZoomedBlockID != nil {
		t.Errorf("w1 zoom not cleared after cross-window swap: zoomed=%v tiled=%v", w1.ZoomedBlockID, w1.TiledZoomedBlockID)
	}
}

func TestSwapBlocksTiledAndFloat(t *testing.T) {
	t.Run("same window", func(t *testing.T) {
		fake := tmuxctl.NewFakeServer()
		s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
		if err != nil {
			t.Fatal(err)
		}
		f := newFixture(t, fake, "fake")
		sid := f.b.IDs.Rex("session", s.SessionID)
		w1ID := f.b.IDs.Rex("window", s.WindowID)
		b1 := f.b.IDs.Rex("block", s.PaneID)

		var nl backend.SessionNewLayerResult
		f.must(t, "session.new_layer", map[string]any{
			"session_id": sid, "window_id": w1ID, "bounds": []float64{0.1, 0.2, 0.5, 0.6}, "layout": block("fl"),
		}, &nl)
		flLayerID := *nl.LayerID
		bFl := nl.BlockIDs[0]

		var res backend.SessionSwapBlocksResult
		f.must(t, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": bFl,
		}, &res)

		v := f.view(t, sid)
		w1 := windowByID(t, v, w1ID)
		if got := tiledBlockIDs(w1); !slices.Equal(got, []string{bFl}) {
			t.Fatalf("tiled blocks after swap = %v, want [%s]", got, bFl)
		}
		fl := floatLayerByID(t, w1, flLayerID)
		if len(fl.Blocks) != 1 || backend.Val(fl.Blocks[0].BlockID) != b1 {
			t.Fatalf("floating layer blocks = %+v, want [%s]", fl.Blocks, b1)
		}
		if !slices.Equal(fl.Bounds, []float64{0.1, 0.2, 0.5, 0.6}) {
			t.Errorf("floating layer bounds = %v, want [0.1 0.2 0.5 0.6]", fl.Bounds)
		}
		// Verify float user options were cleared on the newly tiled pane and set on the newly floating pane.
		flNative, _ := f.b.IDs.Native(bFl)
		b1Native, _ := f.b.IDs.Native(b1)
		if got := fake.Option("pane", flNative, "@rex_float_parent"); got != "" {
			t.Errorf("newly tiled pane %s still has @rex_float_parent=%q", flNative, got)
		}
		if got := fake.Option("pane", b1Native, "@rex_float_layer"); got != flLayerID {
			t.Errorf("newly floating pane %s @rex_float_layer=%q, want %q", b1Native, got, flLayerID)
		}
	})

	t.Run("cross window with minimized float", func(t *testing.T) {
		fake := tmuxctl.NewFakeServer()
		s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
		if err != nil {
			t.Fatal(err)
		}
		f := newFixture(t, fake, "fake")
		sid := f.b.IDs.Rex("session", s.SessionID)
		w1ID := f.b.IDs.Rex("window", s.WindowID)
		b1 := f.b.IDs.Rex("block", s.PaneID)

		var nw backend.SessionNewWindowResult
		f.must(t, "session.new_window", map[string]any{
			"session_id": sid, "window_label": "w2", "layout": block("b2"),
		}, &nw)
		w2ID := *nw.WindowID
		b2 := nw.BlockIDs[0]

		var nl backend.SessionNewLayerResult
		f.must(t, "session.new_layer", map[string]any{
			"session_id": sid, "window_id": w2ID, "bounds": []float64{0.2, 0.1, 0.4, 0.5}, "layout": block("fl2"),
		}, &nl)
		flLayerID := *nl.LayerID
		bFl := nl.BlockIDs[0]

		f.must(t, "session.set_layer_state", map[string]any{
			"session_id": sid, "layer_id": flLayerID, "state": "minimized",
		}, nil)

		var res backend.SessionSwapBlocksResult
		f.must(t, "session.swap_blocks", map[string]any{
			"session_id": sid, "block_id": b1, "other_block_id": bFl,
		}, &res)

		v := f.view(t, sid)
		w1 := windowByID(t, v, w1ID)
		w2 := windowByID(t, v, w2ID)
		if got := tiledBlockIDs(w1); !slices.Equal(got, []string{bFl}) {
			t.Fatalf("w1 tiled blocks = %v, want [%s]", got, bFl)
		}
		if got := tiledBlockIDs(w2); !slices.Equal(got, []string{b2}) {
			t.Fatalf("w2 tiled blocks = %v, want [%s]", got, b2)
		}
		fl := floatLayerByID(t, w2, flLayerID)
		if len(fl.Blocks) != 1 || backend.Val(fl.Blocks[0].BlockID) != b1 {
			t.Fatalf("w2 floating layer blocks = %+v, want [%s]", fl.Blocks, b1)
		}
		if backend.Val(fl.State) != "minimized" {
			t.Errorf("floating layer minimized state lost: state=%q", backend.Val(fl.State))
		}
		flNative, _ := f.b.IDs.Native(bFl)
		if got := fake.Option("pane", flNative, "@rex_float_min"); got != "" {
			t.Errorf("newly tiled pane still has @rex_float_min=%q", got)
		}
	})
}

func TestSwapBlocksFloatAndFloat(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fake, "fake")
	sid := f.b.IDs.Rex("session", s.SessionID)
	w1ID := f.b.IDs.Rex("window", s.WindowID)

	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{"session_id": sid, "window_label": "w2", "layout": block("b2")}, &nw)
	w2ID := *nw.WindowID

	var nl1, nl2, nl3 backend.SessionNewLayerResult
	f.must(t, "session.new_layer", map[string]any{
		"session_id": sid, "window_id": w1ID, "bounds": []float64{0.05, 0.05, 0.4, 0.4}, "layout": block("f1"),
	}, &nl1)
	f.must(t, "session.new_layer", map[string]any{
		"session_id": sid, "window_id": w1ID, "bounds": []float64{0.5, 0.5, 0.4, 0.4}, "layout": block("f2"),
	}, &nl2)
	f.must(t, "session.new_layer", map[string]any{
		"session_id": sid, "window_id": w2ID, "bounds": []float64{0.2, 0.2, 0.6, 0.6}, "layout": block("f3"),
	}, &nl3)

	l1, bf1 := *nl1.LayerID, nl1.BlockIDs[0]
	l2, bf2 := *nl2.LayerID, nl2.BlockIDs[0]
	l3, bf3 := *nl3.LayerID, nl3.BlockIDs[0]

	// Same-window float<->float swap.
	f.must(t, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": bf1, "other_block_id": bf2,
	}, nil)
	v := f.view(t, sid)
	w1 := windowByID(t, v, w1ID)
	if got := backend.Val(floatLayerByID(t, w1, l1).Blocks[0].BlockID); got != bf2 {
		t.Fatalf("after same-window float swap, l1 holds %s, want %s", got, bf2)
	}
	if got := backend.Val(floatLayerByID(t, w1, l2).Blocks[0].BlockID); got != bf1 {
		t.Fatalf("after same-window float swap, l2 holds %s, want %s", got, bf1)
	}

	// Cross-window float<->float swap (l1 now holds bf2; swap bf2 with bf3 in w2's l3).
	f.must(t, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": bf2, "other_block_id": bf3,
	}, nil)
	v = f.view(t, sid)
	w1 = windowByID(t, v, w1ID)
	w2 := windowByID(t, v, w2ID)
	if got := backend.Val(floatLayerByID(t, w1, l1).Blocks[0].BlockID); got != bf3 {
		t.Fatalf("after cross-window float swap, w1.l1 holds %s, want %s", got, bf3)
	}
	if got := backend.Val(floatLayerByID(t, w2, l3).Blocks[0].BlockID); got != bf2 {
		t.Fatalf("after cross-window float swap, w2.l3 holds %s, want %s", got, bf2)
	}
}

func TestSessionMovePersistsAcrossRestart(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	s0, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "alpha"})
	s1, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "beta"})
	s2, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "gamma"})

	f1 := newFixture(t, fake, "persist-test")
	sid0 := f1.b.IDs.Rex("session", s0.SessionID)
	sid2 := f1.b.IDs.Rex("session", s2.SessionID)

	// Move gamma ($2) before alpha ($0) -> expected order: gamma, alpha, beta.
	f1.must(t, "session.move", map[string]any{"session_id": sid2, "before_session_id": sid0}, nil)

	var list1 backend.SessionListResult
	f1.must(t, "session.list", nil, &list1)
	got1 := []string{list1.Sessions[0].Label, list1.Sessions[1].Label, list1.Sessions[2].Label}
	if !slices.Equal(got1, []string{"gamma", "alpha", "beta"}) {
		t.Fatalf("session.list after move = %v, want [gamma alpha beta]", got1)
	}

	// Verify tmux server option @rex_session_order was persisted.
	wantOpt := strings.Join([]string{s2.SessionID, s0.SessionID, s1.SessionID}, ",")
	if got := fake.Option("server", "", "@rex_session_order"); got != wantOpt {
		t.Fatalf("@rex_session_order = %q, want %q", got, wantOpt)
	}

	// Brand-new Backend against the same tmux server must restore the persisted order.
	f2 := newFixture(t, fake, "persist-test")
	var list2 backend.SessionListResult
	f2.must(t, "session.list", nil, &list2)
	got2 := []string{list2.Sessions[0].Label, list2.Sessions[1].Label, list2.Sessions[2].Label}
	if !slices.Equal(got2, []string{"gamma", "alpha", "beta"}) {
		t.Fatalf("fresh backend session.list = %v, want [gamma alpha beta]", got2)
	}

	// Destroy alpha ($0) and add delta ($3); surviving order stays [gamma, beta, delta].
	if err := fake.KillSession(t.Context(), s0.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "delta"}); err != nil {
		t.Fatal(err)
	}
	if err := f2.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var list3 backend.SessionListResult
	f2.must(t, "session.list", nil, &list3)
	got3 := []string{list3.Sessions[0].Label, list3.Sessions[1].Label, list3.Sessions[2].Label}
	if !slices.Equal(got3, []string{"gamma", "beta", "delta"}) {
		t.Fatalf("session.list after destroy+create = %v, want [gamma beta delta]", got3)
	}
}

func TestSpawnOptionsCommandAndArgs(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	f := newFixture(t, fake, "spawn-args")

	// 1. command (string) + args -> merged into argv, line empty.
	var c1 backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{
		"label": "str-args",
		"initial_windows": []map[string]any{{
			"layout": map[string]any{"block": map[string]any{
				"flavor": rex.ShellFlavor,
				"options": map[string]any{
					"command": "python3",
					"args":    []string{"-c", "print(1)"},
				},
			}},
		}},
	}, &c1)
	p1, _ := f.b.IDs.Native(c1.InitialWindows[0].BlockIDs[0])
	_, argv1, line1, _, ok := fake.Spawned(p1)
	if !ok || line1 != "" || !slices.Equal(argv1, []string{"python3", "-c", "print(1)"}) {
		t.Fatalf("command string + args: argv=%q line=%q ok=%v; want argv=[python3 -c print(1)] line=\"\"", argv1, line1, ok)
	}

	// 2. command (array) + args -> merged into argv, line empty.
	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{
		"session_id": c1.SessionID,
		"layout": map[string]any{"block": map[string]any{
			"flavor": rex.ShellFlavor,
			"options": map[string]any{
				"command": []string{"sh", "-c"},
				"args":    []string{"echo hi"},
			},
		}},
	}, &nw)
	p2, _ := f.b.IDs.Native(nw.BlockIDs[0])
	_, argv2, line2, _, ok := fake.Spawned(p2)
	if !ok || line2 != "" || !slices.Equal(argv2, []string{"sh", "-c", "echo hi"}) {
		t.Fatalf("command array + args: argv=%q line=%q ok=%v; want argv=[sh -c echo hi] line=\"\"", argv2, line2, ok)
	}

	// 3. command (string) without args -> stays line.
	var ns backend.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{
		"session_id": c1.SessionID,
		"anchor_id":  nw.BlockIDs[0],
		"direction":  "horizontal",
		"side":       "after",
		"layout": map[string]any{"block": map[string]any{
			"flavor": rex.ShellFlavor,
			"options": map[string]any{
				"command": "echo hi && sleep 1",
			},
		}},
	}, &ns)
	p3, _ := f.b.IDs.Native(ns.BlockIDs[0])
	_, argv3, line3, _, ok := fake.Spawned(p3)
	if !ok || len(argv3) != 0 || line3 != "echo hi && sleep 1" {
		t.Fatalf("command string alone: argv=%q line=%q ok=%v; want line=%q", argv3, line3, ok, "echo hi && sleep 1")
	}
}

func TestSpawnOptionsSize(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	f := newFixture(t, fake, "spawn-size")

	// 1. session.create passes initial -x/-y AND records WantSize (incl. cell px).
	var c1 backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{
		"label": "sized",
		"initial_windows": []map[string]any{{
			"layout": map[string]any{"block": map[string]any{
				"flavor": rex.ShellFlavor,
				"options": map[string]any{
					"size": map[string]any{
						"columns":        110,
						"rows":           35,
						"cell_width_px":  10,
						"cell_height_px": 20,
					},
				},
			}},
		}},
	}, &c1)
	w0Native, _ := f.b.IDs.Native(c1.InitialWindows[0].WindowID)
	if cols, rows := fake.WindowSize(w0Native); cols != 110 || rows != 35 {
		t.Fatalf("NewSession initial window size = %dx%d, want 110x35", cols, rows)
	}
	var sz1 backend.TerminalSizeResult
	f.must(t, "com.superlogical.terminal.size", map[string]any{
		"session_id": c1.SessionID, "block_id": c1.InitialWindows[0].BlockIDs[0],
	}, &sz1)
	if sz1.Columns != 110 || sz1.Rows != 35 || sz1.CellWidthPx != 10 || sz1.CellHeightPx != 20 {
		t.Fatalf("session.create terminal.size = %+v, want 110x35 (10x20)", sz1)
	}

	// 2. session.new_window applies options.size via WantSize + ClaimCreated.
	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{
		"session_id": c1.SessionID,
		"layout": map[string]any{"block": map[string]any{
			"flavor": rex.ShellFlavor,
			"options": map[string]any{
				"size": map[string]any{
					"columns":        95,
					"rows":           28,
					"cell_width_px":  9,
					"cell_height_px": 18,
				},
			},
		}},
	}, &nw)
	var sz2 backend.TerminalSizeResult
	f.must(t, "com.superlogical.terminal.size", map[string]any{
		"session_id": c1.SessionID, "block_id": nw.BlockIDs[0],
	}, &sz2)
	if sz2.Columns != 95 || sz2.Rows != 28 || sz2.CellWidthPx != 9 || sz2.CellHeightPx != 18 {
		t.Fatalf("session.new_window terminal.size = %+v, want 95x28 (9x18)", sz2)
	}

	// 3. session.new_layer applies options.size via WantSize + ClaimCreated.
	var nl backend.SessionNewLayerResult
	f.must(t, "session.new_layer", map[string]any{
		"session_id": c1.SessionID,
		"window_id":  *nw.WindowID,
		"bounds":     []float64{0.1, 0.1, 0.5, 0.5},
		"layout": map[string]any{"block": map[string]any{
			"flavor": rex.ShellFlavor,
			"options": map[string]any{
				"size": map[string]any{"columns": 70, "rows": 20},
			},
		}},
	}, &nl)
	var sz3 backend.TerminalSizeResult
	f.must(t, "com.superlogical.terminal.size", map[string]any{
		"session_id": c1.SessionID, "block_id": nl.BlockIDs[0],
	}, &sz3)
	if sz3.Columns != 70 || sz3.Rows != 20 {
		t.Fatalf("session.new_layer terminal.size = %+v, want 70x20", sz3)
	}
}

func TestTerminalClearAlternateScreenGuard(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fake, "clear-alt")
	sid := f.b.IDs.Rex("session", s.SessionID)
	bid := f.b.IDs.Rex("block", s.PaneID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)

	stream, err := f.conn.Terminal(f.ctx, sid, bid)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	streamReady(t, stream)

	// Enter alternate screen (e.g., vim / Claude Code fullscreen TUI).
	fake.WriteOutput(s.PaneID, []byte("\x1b[?1049hALT_VIEW"))
	readUntil(t, stream, "ALT_VIEW")

	// Clear must NOT wipe the alternate screen or blast clear escape codes to viewers.
	f.must(t, "com.superlogical.terminal.clear", map[string]any{"session_id": sid, "block_id": bid}, nil)
	fake.WriteOutput(s.PaneID, []byte("ALT_AFTER"))
	outAlt, _ := readUntil(t, stream, "ALT_AFTER")
	if strings.Contains(outAlt, "\x1b[2J\x1b[3J\x1b[H") {
		t.Fatalf("terminal.clear blasted clear sequence during alternate screen: %q", outAlt)
	}
	if n := fake.ClearedHistory(s.PaneID); n != 0 {
		t.Fatalf("terminal.clear called ClearHistory %d times during alternate screen; want 0", n)
	}

	// Leave alternate screen: clear must now work normally.
	fake.WriteOutput(s.PaneID, []byte("\x1b[?1049lNORMAL_VIEW"))
	readUntil(t, stream, "NORMAL_VIEW")

	f.must(t, "com.superlogical.terminal.clear", map[string]any{"session_id": sid, "block_id": bid}, nil)
	fake.WriteOutput(s.PaneID, []byte("NORMAL_AFTER"))
	outNorm, _ := readUntil(t, stream, "NORMAL_AFTER")
	if !strings.Contains(outNorm, "\x1b[2J\x1b[3J\x1b[H") {
		t.Fatalf("terminal.clear did not clear viewer on normal screen: %q", outNorm)
	}
	if n := fake.ClearedHistory(s.PaneID); n != 1 {
		t.Fatalf("terminal.clear ClearHistory count = %d, want 1", n)
	}
}

func TestTerminalFormatUnwrapPlumbing(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	s, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	if err != nil {
		t.Fatal(err)
	}
	fake.WriteOutput(s.PaneID, []byte("hello   \n"))
	f := newFixture(t, fake, "format-unwrap")
	sid := f.b.IDs.Rex("session", s.SessionID)
	bid := f.b.IDs.Rex("block", s.PaneID)

	var fm backend.TerminalFormatResult
	f.must(t, "com.superlogical.terminal.format", map[string]any{
		"session_id": sid, "block_id": bid, "format": "text",
	}, &fm)
	got, ok := fake.LastFormat(s.PaneID)
	if !ok || got.Unwrap || !got.KeepSpaces || got.EscapeANSI {
		t.Fatalf("default format call = %+v (ok=%v), want Unwrap=false KeepSpaces=true EscapeANSI=false", got, ok)
	}

	f.must(t, "com.superlogical.terminal.format", map[string]any{
		"session_id": sid, "block_id": bid, "format": "text", "unwrap": true, "trim": true,
	}, &fm)
	got, ok = fake.LastFormat(s.PaneID)
	if !ok || !got.Unwrap || got.KeepSpaces || got.EscapeANSI {
		t.Fatalf("unwrap+trim format call = %+v (ok=%v), want Unwrap=true KeepSpaces=false EscapeANSI=false", got, ok)
	}
	if fm.Content != "hello\n" {
		t.Fatalf("trimmed content = %q, want %q", fm.Content, "hello\n")
	}
}

func TestRealTmuxP0Features(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	srv, err := tmuxctl.StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := tmuxctl.NewCLIDriver(srv.Target)

	// 1. terminal.format unwrap joins wrapped lines (-J) and respects trim.
	t.Run("format unwrap", func(t *testing.T) {
		f := newFixture(t, d, srv.Target.Label()+"-unwrap")
		longLine := "START_" + strings.Repeat("A", 40) + "_END"
		var c backend.SessionCreateResult
		f.must(t, "session.create", map[string]any{
			"label": "unwrap-sess",
			"initial_windows": []map[string]any{{
				"layout": map[string]any{"block": map[string]any{
					"flavor": rex.ShellFlavor,
					"options": map[string]any{
						"command": "sh",
						"args":    []string{"-c", "printf '%s\\n' '" + longLine + "'; exec sleep 60"},
						"size":    map[string]any{"columns": 20, "rows": 10},
					},
				}},
			}},
		}, &c)
		sid := c.SessionID
		bid := c.InitialWindows[0].BlockIDs[0]
		defer f.call(t, "session.destroy", map[string]any{"session_id": sid}, nil)

		// Wait for the pane to print the wrapped line.
		var wrapped backend.TerminalFormatResult
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			f.must(t, "com.superlogical.terminal.format", map[string]any{
				"session_id": sid, "block_id": bid, "format": "text", "trim": true,
			}, &wrapped)
			if strings.Contains(wrapped.Content, "_END") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("pane never printed long line; got %q", wrapped.Content)
			}
		}
		if strings.Contains(wrapped.Content, longLine) {
			t.Fatalf("expected wrapped line without unwrap in 20-col pane, got %q", wrapped.Content)
		}

		var unwrapped backend.TerminalFormatResult
		f.must(t, "com.superlogical.terminal.format", map[string]any{
			"session_id": sid, "block_id": bid, "format": "text", "trim": true, "unwrap": true,
		}, &unwrapped)
		if !strings.Contains(unwrapped.Content, longLine) {
			t.Fatalf("unwrap=true did not join wrapped line:\ngot:  %q\nwant substring: %q", unwrapped.Content, longLine)
		}
	})

	// 2. session.move persists across a fresh Backend against real tmux.
	t.Run("session move persistence", func(t *testing.T) {
		f1 := newFixture(t, d, srv.Target.Label()+"-order")
		var c1, c2, c3 backend.SessionCreateResult
		f1.must(t, "session.create", map[string]any{"label": "ord-a", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"command": "sleep", "args": []string{"60"}}}}}}}, &c1)
		f1.must(t, "session.create", map[string]any{"label": "ord-b", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"command": "sleep", "args": []string{"60"}}}}}}}, &c2)
		f1.must(t, "session.create", map[string]any{"label": "ord-c", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"command": "sleep", "args": []string{"60"}}}}}}}, &c3)
		defer f1.call(t, "session.destroy", map[string]any{"session_id": c1.SessionID}, nil)
		defer f1.call(t, "session.destroy", map[string]any{"session_id": c2.SessionID}, nil)
		defer f1.call(t, "session.destroy", map[string]any{"session_id": c3.SessionID}, nil)

		f1.must(t, "session.move", map[string]any{"session_id": c3.SessionID, "before_session_id": c1.SessionID}, nil)

		f2 := newFixture(t, d, srv.Target.Label()+"-order")
		var list backend.SessionListResult
		f2.must(t, "session.list", nil, &list)
		var labels []string
		for _, s := range list.Sessions {
			labels = append(labels, s.Label)
		}
		if !slices.Equal(labels, []string{"ord-c", "ord-a", "ord-b"}) {
			t.Fatalf("fresh backend real tmux session order = %v, want [ord-c ord-a ord-b]", labels)
		}
	})

	// 3. session.swap_blocks cross-window and tiled<->float against real tmux.
	t.Run("swap blocks real tmux", func(t *testing.T) {
		f := newFixture(t, d, srv.Target.Label()+"-swap")
		var c backend.SessionCreateResult
		f.must(t, "session.create", map[string]any{
			"label": "swap-real",
			"initial_windows": []map[string]any{{
				"layout": map[string]any{"block": map[string]any{
					"flavor":  rex.ShellFlavor,
					"options": map[string]any{"command": "sleep", "args": []string{"60"}},
				}},
			}},
		}, &c)
		sid := c.SessionID
		w1ID := c.InitialWindows[0].WindowID
		b1 := c.InitialWindows[0].BlockIDs[0]
		defer f.call(t, "session.destroy", map[string]any{"session_id": sid}, nil)

		var nw backend.SessionNewWindowResult
		f.must(t, "session.new_window", map[string]any{
			"session_id": sid,
			"layout": map[string]any{"block": map[string]any{
				"flavor":  rex.ShellFlavor,
				"options": map[string]any{"command": "sleep", "args": []string{"60"}},
			}},
		}, &nw)
		w2ID := *nw.WindowID
		b2 := nw.BlockIDs[0]

		var nl backend.SessionNewLayerResult
		f.must(t, "session.new_layer", map[string]any{
			"session_id": sid,
			"window_id":  w2ID,
			"bounds":     []float64{0.1, 0.1, 0.5, 0.5},
			"layout": map[string]any{"block": map[string]any{
				"flavor":  rex.ShellFlavor,
				"options": map[string]any{"command": "sleep", "args": []string{"60"}},
			}},
		}, &nl)
		flID := *nl.LayerID
		bFl := nl.BlockIDs[0]

		// Cross-window tiled<->tiled swap.
		f.must(t, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b1, "other_block_id": b2}, nil)
		v := f.view(t, sid)
		if got := tiledBlockIDs(windowByID(t, v, w1ID)); !slices.Equal(got, []string{b2}) {
			t.Fatalf("after cross-window tiled swap, w1 = %v, want [%s]", got, b2)
		}
		if got := tiledBlockIDs(windowByID(t, v, w2ID)); !slices.Equal(got, []string{b1}) {
			t.Fatalf("after cross-window tiled swap, w2 = %v, want [%s]", got, b1)
		}

		// Cross-window tiled (b2 in w1) <-> float (bFl in w2) swap.
		f.must(t, "session.swap_blocks", map[string]any{"session_id": sid, "block_id": b2, "other_block_id": bFl}, nil)
		v = f.view(t, sid)
		if got := tiledBlockIDs(windowByID(t, v, w1ID)); !slices.Equal(got, []string{bFl}) {
			t.Fatalf("after cross-window tiled<->float swap, w1 = %v, want [%s]", got, bFl)
		}
		if got := backend.Val(floatLayerByID(t, windowByID(t, v, w2ID), flID).Blocks[0].BlockID); got != b2 {
			t.Fatalf("after cross-window tiled<->float swap, w2 float = %s, want %s", got, b2)
		}
	})
}
