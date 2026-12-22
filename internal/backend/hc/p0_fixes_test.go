package hc

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/util"
)

func TestSessionSwapBlocksCrossWindowAndFloating(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.PersistDoc = true

	t1 := fs.AddTerminal(hcctl.Terminal{
		Address: "t1", ID: "t1", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w1", "rex.window_label": "alpha"},
	})
	t2 := fs.AddTerminal(hcctl.Terminal{
		Address: "t2", ID: "t2", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w1", "rex.window_label": "alpha"},
	})
	t3 := fs.AddTerminal(hcctl.Terminal{
		Address: "t3", ID: "t3", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w1", "rex.window_label": "alpha"},
	})
	t4 := fs.AddTerminal(hcctl.Terminal{
		Address: "t4", ID: "t4", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w1", "rex.window_label": "alpha"},
	})
	t5 := fs.AddTerminal(hcctl.Terminal{
		Address: "t5", ID: "t5", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w2", "rex.window_label": "beta"},
	})
	t6 := fs.AddTerminal(hcctl.Terminal{
		Address: "t6", ID: "t6", CWD: "/tmp/swap",
		Labels: hcctl.Labels{"rex.session": "swap", "rex.window": "w2", "rex.window_label": "beta"},
	})

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBackend(t, b)
	w := b.snapshot()
	sid := b.IDs.Rex("session", w.SessOf[t1])
	w1ID := b.IDs.Rex("window", w.WinOf[t1])
	w2ID := b.IDs.Rex("window", w.WinOf[t5])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)
	b3 := b.IDs.Rex("block", t3)
	b4 := b.IDs.Rex("block", t4)
	b5 := b.IDs.Rex("block", t5)
	b6 := b.IDs.Rex("block", t6)

	getWin := func(wid string) rex.Window {
		t.Helper()
		var v rex.View
		if err := c.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
			t.Fatal(err)
		}
		for _, rw := range v.Windows {
			if rw.WindowID == wid {
				return rw
			}
		}
		t.Fatalf("window %s not found in %+v", wid, v.Windows)
		return rex.Window{}
	}

	// Self-swap is rejected.
	var re *rex.Error
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": b1,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("self swap err = %v, want bad_request", err)
	}

	// Float b3 and b4 in W1 -> W1 tiled is [b1, b2] (b1 before, b2 after), floats are [b3, b4].
	var fl3, fl4 struct {
		LayerID string `json:"layer_id"`
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b3, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl3); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b4, "bounds": []float64{0.5, 0.5, 0.3, 0.3},
	}, &fl4); err != nil {
		t.Fatal(err)
	}

	// 1. Same-window tiled <-> floating swap (with tiled zoom on b1).
	if err := c.Call(ctx, "session.zoom_block", map[string]any{
		"session_id": sid, "block_id": b1, "zoom": true,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": b3,
	}, nil); err != nil {
		t.Fatalf("same-window tiled<->float swap: %v", err)
	}
	rw1 := getWin(w1ID)
	if rw1.Layers[0].Layout.Split == nil || rw1.Layers[0].Layout.Split.Before.BlockID != b3 || rw1.Layers[0].Layout.Split.After.BlockID != b2 {
		t.Fatalf("W1 tiled layout after tiled<->float swap = %+v, want before=%s after=%s", rw1.Layers[0].Layout, b3, b2)
	}
	var gotFl3 *rex.Layer
	for i := range rw1.Layers {
		if rw1.Layers[i].LayerID == fl3.LayerID {
			gotFl3 = &rw1.Layers[i]
		}
	}
	if gotFl3 == nil || len(gotFl3.Blocks) != 1 || gotFl3.Blocks[0].BlockID != b1 {
		t.Fatalf("W1 float layer %s after swap = %+v, want block %s", fl3.LayerID, gotFl3, b1)
	}
	if rw1.TiledZoomedBlockID != nil || rw1.ZoomedBlockID != nil {
		t.Fatalf("expected tiled zoom cleared when zoomed block floated, got tiled=%v zoomed=%v", rw1.TiledZoomedBlockID, rw1.ZoomedBlockID)
	}
	if !strPtrIs(rw1.FocusedBlockID, b1) {
		t.Fatalf("W1 focused = %v, want %s", rw1.FocusedBlockID, b1)
	}

	// 2. Same-window float <-> float swap (one minimized, focused block moves into minimized slot -> focus stays visible).
	if err := c.Call(ctx, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl4.LayerID, "state": "minimized",
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.focus_block", map[string]any{
		"session_id": sid, "block_id": b1,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b1, "other_block_id": b4,
	}, nil); err != nil {
		t.Fatalf("same-window float<->float swap: %v", err)
	}
	rw1 = getWin(w1ID)
	var fl3Block, fl4Block string
	for _, l := range rw1.Layers {
		if l.LayerID == fl3.LayerID && len(l.Blocks) == 1 {
			fl3Block = l.Blocks[0].BlockID
		}
		if l.LayerID == fl4.LayerID && len(l.Blocks) == 1 {
			fl4Block = l.Blocks[0].BlockID
		}
	}
	if fl3Block != b4 || fl4Block != b1 {
		t.Fatalf("float<->float swap layers: fl3=%s (want %s), fl4=%s (want %s)", fl3Block, b4, fl4Block, b1)
	}
	if !strPtrIs(rw1.FocusedBlockID, b4) {
		t.Fatalf("focus after swapping into minimized float = %v, want visible %s", rw1.FocusedBlockID, b4)
	}

	// 3. Cross-window tiled <-> tiled swap: W1's tiled b3 (before) <-> W2's tiled b5 (before).
	if err := c.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.focus_block", map[string]any{"session_id": sid, "block_id": b5}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b3, "other_block_id": b5,
	}, nil); err != nil {
		t.Fatalf("cross-window tiled<->tiled swap: %v", err)
	}
	snap3, _ := fs.TerminalSnapshot(t3)
	snap5, _ := fs.TerminalSnapshot(t5)
	if snap3.Labels["rex.window"] != "w2" || snap3.Labels["rex.window_label"] != "beta" {
		t.Fatalf("t3 labels after cross-window swap = %+v, want w2/beta", snap3.Labels)
	}
	if snap5.Labels["rex.window"] != "w1" || snap5.Labels["rex.window_label"] != "alpha" {
		t.Fatalf("t5 labels after cross-window swap = %+v, want w1/alpha", snap5.Labels)
	}
	rw1, rw2 := getWin(w1ID), getWin(w2ID)
	if rw1.Layers[0].Layout.Split == nil || rw1.Layers[0].Layout.Split.Before.BlockID != b5 || rw1.Layers[0].Layout.Split.After.BlockID != b2 {
		t.Fatalf("W1 tiled layout after cross-window swap = %+v, want before=%s after=%s", rw1.Layers[0].Layout, b5, b2)
	}
	if rw2.Layers[0].Layout.Split == nil || rw2.Layers[0].Layout.Split.Before.BlockID != b3 || rw2.Layers[0].Layout.Split.After.BlockID != b6 {
		t.Fatalf("W2 tiled layout after cross-window swap = %+v, want before=%s after=%s", rw2.Layers[0].Layout, b3, b6)
	}
	if !strPtrIs(rw1.FocusedBlockID, b5) || !strPtrIs(rw2.FocusedBlockID, b3) {
		t.Fatalf("focused after cross-window swap: W1=%v (want %s), W2=%v (want %s)", rw1.FocusedBlockID, b5, rw2.FocusedBlockID, b3)
	}

	// 4. Cross-window floating <-> tiled swap: W1's float b4 (fl3) <-> W2's tiled b6 (after).
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b4, "other_block_id": b6,
	}, nil); err != nil {
		t.Fatalf("cross-window float<->tiled swap: %v", err)
	}
	snap4, _ := fs.TerminalSnapshot(t4)
	snap6, _ := fs.TerminalSnapshot(t6)
	if snap4.Labels["rex.window"] != "w2" || snap6.Labels["rex.window"] != "w1" {
		t.Fatalf("labels after cross-window float<->tiled: t4=%+v t6=%+v", snap4.Labels, snap6.Labels)
	}
	rw1, rw2 = getWin(w1ID), getWin(w2ID)
	foundFl3 := false
	for _, l := range rw1.Layers {
		if l.LayerID == fl3.LayerID && len(l.Blocks) == 1 && l.Blocks[0].BlockID == b6 {
			foundFl3 = true
		}
	}
	if !foundFl3 {
		t.Fatalf("W1 float %s did not receive b6 (%s): %+v", fl3.LayerID, b6, rw1.Layers)
	}
	if rw2.Layers[0].Layout.Split == nil || rw2.Layers[0].Layout.Split.Before.BlockID != b3 || rw2.Layers[0].Layout.Split.After.BlockID != b4 {
		t.Fatalf("W2 tiled layout after cross-window float<->tiled = %+v, want before=%s after=%s", rw2.Layers[0].Layout, b3, b4)
	}

	// 5. Cross-window float <-> float swap: float b4 in W2, then swap W1's float b6 (fl3) <-> W2's float b4 (flW2).
	var flW2 struct {
		LayerID string `json:"layer_id"`
	}
	if err := c.Call(ctx, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b4, "bounds": []float64{0.2, 0.2, 0.5, 0.5},
	}, &flW2); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id": sid, "block_id": b6, "other_block_id": b4,
	}, nil); err != nil {
		t.Fatalf("cross-window float<->float swap: %v", err)
	}
	rw1, rw2 = getWin(w1ID), getWin(w2ID)
	w1HasB4, w2HasB6 := false, false
	for _, l := range rw1.Layers {
		if l.LayerID == fl3.LayerID && len(l.Blocks) == 1 && l.Blocks[0].BlockID == b4 {
			w1HasB4 = true
		}
	}
	for _, l := range rw2.Layers {
		if l.LayerID == flW2.LayerID && len(l.Blocks) == 1 && l.Blocks[0].BlockID == b6 {
			w2HasB6 = true
		}
	}
	if !w1HasB4 || !w2HasB6 {
		t.Fatalf("cross-window float<->float swap failed: W1=%+v W2=%+v", rw1.Layers, rw2.Layers)
	}

	// Verify doc persistence across backend restart.
	b.flushLayoutDoc(ctx)
	bReload := New(hcctl.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer bReload.Close()
	if err := bReload.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	vReload, err := bReload.view(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(vReload.Windows) != 2 {
		t.Fatalf("reloaded windows = %d, want 2", len(vReload.Windows))
	}
	for _, rw := range vReload.Windows {
		if *rw.WindowID == w1ID {
			if rw.Layers[0].Layout.Split == nil || *rw.Layers[0].Layout.Split.Before.BlockID != b5 {
				t.Fatalf("reloaded W1 tiled layout lost swap: %+v", rw.Layers[0].Layout)
			}
		}
	}
}

func TestSessionSwapBlocksCrossWindowPinsUnlabeledSiblings(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.PersistDoc = false

	p1 := fs.AddTerminal(hcctl.Terminal{Address: "p1", ID: "p1", CWD: "/tmp/pinswap"})
	c1 := fs.AddTerminal(hcctl.Terminal{Address: "c1", ID: "c1", Parent: "p1", CWD: "/tmp/pinswap"})
	r2 := fs.AddTerminal(hcctl.Terminal{Address: "r2", ID: "r2", CWD: "/tmp/pinswap"})

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBackend(t, b)
	w := b.snapshot()
	sid := b.IDs.Rex("session", w.SessOf[p1])
	winA := w.WinOf[p1]
	winB := w.WinOf[r2]

	if err := c.Call(ctx, "session.swap_blocks", map[string]any{
		"session_id":     sid,
		"block_id":       b.IDs.Rex("block", p1),
		"other_block_id": b.IDs.Rex("block", r2),
	}, nil); err != nil {
		t.Fatalf("cross-window unlabeled root swap: %v", err)
	}
	w = b.snapshot()
	if len(w.BySess[w.SessOf[p1]].Windows) != 2 {
		t.Fatalf("window count after swap = %d, want 2", len(w.BySess[w.SessOf[p1]].Windows))
	}
	if w.WinOf[r2] != winA || w.WinOf[c1] != winA || w.WinOf[p1] != winB {
		t.Fatalf("windows after swap: r2=%q c1=%q (want %q), p1=%q (want %q)", w.WinOf[r2], w.WinOf[c1], winA, w.WinOf[p1], winB)
	}
}

func TestSessionMoveAndMoveWindowDocPersistence(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	fs.AddTerminal(hcctl.Terminal{Address: "t1", ID: "t1", CWD: "/tmp/s1", Labels: hcctl.Labels{"rex.session": "s1", "rex.window": "w1"}})
	fs.AddTerminal(hcctl.Terminal{Address: "t2", ID: "t2", CWD: "/tmp/s1", Labels: hcctl.Labels{"rex.session": "s1", "rex.window": "w2"}})
	fs.AddTerminal(hcctl.Terminal{Address: "t3", ID: "t3", CWD: "/tmp/s1", Labels: hcctl.Labels{"rex.session": "s1", "rex.window": "w3"}})
	fs.AddTerminal(hcctl.Terminal{Address: "t4", ID: "t4", CWD: "/tmp/s2", Labels: hcctl.Labels{"rex.session": "s2", "rex.window": "w4"}})
	fs.AddTerminal(hcctl.Terminal{Address: "t5", ID: "t5", CWD: "/tmp/s3", Labels: hcctl.Labels{"rex.session": "s3", "rex.window": "w5"}})

	hcClient := hcctl.NewSocketClient(fs.Socket())
	defer hcClient.Close()

	b := New(hcClient, fs.CoreID(), "")
	defer b.Close()
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBackend(t, b)

	s1ID := b.IDs.Rex("session", "\x00s:s1")
	s2ID := b.IDs.Rex("session", "\x00s:s2")
	s3ID := b.IDs.Rex("session", "\x00s:s3")
	w1ID := b.IDs.Rex("window", "\x00w:w1")
	w2ID := b.IDs.Rex("window", "\x00w:w2")
	w3ID := b.IDs.Rex("window", "\x00w:w3")

	// Reorder sessions: move s3 before s1 -> [s3, s1, s2].
	if err := c.Call(ctx, "session.move", map[string]any{
		"session_id":        s3ID,
		"before_session_id": s1ID,
	}, nil); err != nil {
		t.Fatalf("session.move: %v", err)
	}
	// Reorder windows in s1: move w3 before w1 -> [w3, w1, w2].
	if err := c.Call(ctx, "session.move_window", map[string]any{
		"session_id":       s1ID,
		"window_id":        w3ID,
		"before_window_id": w1ID,
	}, nil); err != nil {
		t.Fatalf("session.move_window: %v", err)
	}

	// Flush pending doc save (only writes if scheduleDocSave marked docDirty).
	b.flushLayoutDoc(ctx)

	// Verify doc contains persisted want_sess_ord and win_ord.
	docRes, err := hcClient.DocGet(ctx, b.docName(), "")
	if err != nil {
		t.Fatalf("doc.get: %v", err)
	}
	var rawDoc map[string]json.RawMessage
	if err := json.Unmarshal(docRes.Value, &rawDoc); err != nil {
		t.Fatalf("doc.get unmarshal (%s): %v", string(docRes.Value), err)
	}
	if len(rawDoc["want_sess_ord"]) == 0 || len(rawDoc["win_ord"]) == 0 {
		t.Fatalf("layoutDoc missing ordering fields: %s", string(docRes.Value))
	}

	// Reload into a fresh Backend and verify session and window orders are restored.
	bReload := New(hcClient, fs.CoreID(), "")
	defer bReload.Close()
	if err := bReload.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	cReload, _ := dialTestBackend(t, bReload)

	var ls struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := cReload.Call(ctx, "session.list", nil, &ls); err != nil {
		t.Fatal(err)
	}
	gotSess := make([]string, len(ls.Sessions))
	for i, s := range ls.Sessions {
		gotSess[i] = s.SessionID
	}
	wantSess := []string{s3ID, s1ID, s2ID}
	if !slices.Equal(gotSess, wantSess) {
		t.Fatalf("reloaded session order = %v, want %v", gotSess, wantSess)
	}

	var v rex.View
	if err := cReload.Call(ctx, "session.view", map[string]any{"session_id": s1ID}, &v); err != nil {
		t.Fatal(err)
	}
	gotWins := make([]string, len(v.Windows))
	for i, rw := range v.Windows {
		gotWins[i] = rw.WindowID
	}
	wantWins := []string{w3ID, w1ID, w2ID}
	if !slices.Equal(gotWins, wantWins) {
		t.Fatalf("reloaded window order = %v, want %v", gotWins, wantWins)
	}
}

func TestSpawnOptionsCommandAndArgs(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.PersistDoc = false
	ctx := t.Context()

	cases := []struct {
		name     string
		options  map[string]any
		wantArgv []string
		wantLine string
	}{
		{
			name:     "string command + args combines into argv",
			options:  map[string]any{"command": "sh", "args": []any{"-c", "echo hi"}},
			wantArgv: []string{"sh", "-c", "echo hi"},
		},
		{
			name:     "array command + args appends args",
			options:  map[string]any{"command": []any{"sh", "-e"}, "args": []any{"-c", "echo hi"}},
			wantArgv: []string{"sh", "-e", "-c", "echo hi"},
		},
		{
			name:     "string command without args keeps line",
			options:  map[string]any{"command": "echo hi"},
			wantLine: "echo hi",
		},
		{
			name:     "array command without args keeps argv",
			options:  map[string]any{"command": []any{"cmd", "a"}},
			wantArgv: []string{"cmd", "a"},
		},
		{
			name:     "shell + args combines into argv",
			options:  map[string]any{"shell": "/bin/zsh", "args": []any{"-l"}},
			wantArgv: []string{"/bin/zsh", "-l"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := b.leafSpawnSpec(ctx, map[string]any{
				"block": map[string]any{"flavor": rex.ShellFlavor, "options": tc.options},
			}, "", "")
			if !slices.Equal(spec.argv, tc.wantArgv) || spec.line != tc.wantLine {
				t.Fatalf("leafSpawnSpec(%v) = {argv:%v line:%q}, want {argv:%v line:%q}",
					tc.options, spec.argv, spec.line, tc.wantArgv, tc.wantLine)
			}
		})
	}

	// End-to-end check via session.create so we verify FakeServer receives argv (not sh -c).
	c, _ := dialTestBackend(t, b)
	var created struct {
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := c.Call(ctx, "session.create", map[string]any{
		"label": "cmdargs",
		"initial_windows": []any{map[string]any{
			"layout": map[string]any{
				"block": map[string]any{
					"flavor": rex.ShellFlavor,
					"options": map[string]any{
						"command": "python3",
						"args":    []any{"-c", "print(1)"},
					},
				},
			},
		}},
	}, &created); err != nil {
		t.Fatalf("session.create: %v", err)
	}
	addr, err := b.hcID(created.InitialWindows[0].BlockIDs[0], "block")
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := fs.TerminalSnapshot(addr)
	want := []string{"python3", "-c", "print(1)"}
	if !ok || !slices.Equal(snap.Argv, want) {
		t.Fatalf("spawned terminal argv = %v (ok=%v), want %v", snap.Argv, ok, want)
	}
}

func TestTerminalProcessFixes(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.PersistDoc = false
	fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})

	b.Procs.Describe = func(pid int) (util.ProcessInfo, error) {
		switch pid {
		case 400:
			return util.ProcessInfo{
				PPID: 1, UID: 501, Name: "zsh",
				Path: "/bin/zsh", InvokedPath: "/usr/local/bin/zsh",
			}, nil
		case 401:
			return util.ProcessInfo{
				PPID: 400, UID: 501, Name: "vim",
				Path: "/usr/bin/vim", InvokedPath: "/opt/homebrew/bin/vim",
			}, nil
		case 500:
			t.Errorf("Procs.Describe must not be called for remote PID 500")
			return util.ProcessInfo{}, errors.New("unexpected remote describe")
		default:
			return util.ProcessInfo{}, errors.New("no such process")
		}
	}

	localAddr := fs.AddTerminal(hcctl.Terminal{
		Address: "t1", ID: "t1", CWD: "/tmp/proc", State: "live", PID: 400,
		Argv:       []string{"-zsh"},
		Foreground: &hcctl.Foreground{PID: 401, Name: "vim", CWD: "/tmp/proc", Argv: []string{"vim", "main.go"}},
	})
	remoteAddr := fs.AddTerminal(hcctl.Terminal{
		Address: "gpu/t2", ID: "t2", Host: "gpu", CWD: "/srv", State: "live", PID: 500,
		Argv:       []string{"/bin/bash"},
		Foreground: &hcctl.Foreground{PID: 501, Name: "top", CWD: "/srv"},
	})

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBackend(t, b)
	localSID := b.sessionIDForAddr(localAddr)
	localBID := b.IDs.Rex("block", localAddr)
	remoteSID := b.sessionIDForAddr(remoteAddr)
	remoteBID := b.IDs.Rex("block", remoteAddr)

	callProc := func(sid, bid string) struct {
		Child *struct {
			PID         int64   `json:"pid"`
			Name        string  `json:"name"`
			Path        *string `json:"path"`
			InvokedPath *string `json:"invoked_path"`
			Argv0       *string `json:"argv0"`
		} `json:"child"`
		Foreground *struct {
			PID         int64   `json:"pid"`
			Name        string  `json:"name"`
			Path        *string `json:"path"`
			InvokedPath *string `json:"invoked_path"`
		} `json:"foreground"`
		LastExit *struct {
			ExitCode int64   `json:"exit_code"`
			Error    *string `json:"error"`
		} `json:"last_exit"`
	} {
		t.Helper()
		var res struct {
			Child *struct {
				PID         int64   `json:"pid"`
				Name        string  `json:"name"`
				Path        *string `json:"path"`
				InvokedPath *string `json:"invoked_path"`
				Argv0       *string `json:"argv0"`
			} `json:"child"`
			Foreground *struct {
				PID         int64   `json:"pid"`
				Name        string  `json:"name"`
				Path        *string `json:"path"`
				InvokedPath *string `json:"invoked_path"`
			} `json:"foreground"`
			LastExit *struct {
				ExitCode int64   `json:"exit_code"`
				Error    *string `json:"error"`
			} `json:"last_exit"`
		}
		if err := c.Call(ctx, "block.method", map[string]any{
			"session_id": sid, "block_id": bid, "method": "process",
		}, &res); err != nil {
			t.Fatalf("terminal.process: %v", err)
		}
		return res
	}

	// 1. Local child.Name is root shell ("zsh"), not foreground ("vim"), and Path/InvokedPath are populated.
	got := callProc(localSID, localBID)
	if got.Child == nil || got.Child.Name != "zsh" {
		t.Fatalf("local child = %+v, want name=zsh", got.Child)
	}
	if !strPtrIs(got.Child.Argv0, "-zsh") || !strPtrIs(got.Child.Path, "/bin/zsh") || !strPtrIs(got.Child.InvokedPath, "/usr/local/bin/zsh") {
		t.Fatalf("local child paths = %+v, want argv0=-zsh path=/bin/zsh invoked=/usr/local/bin/zsh", got.Child)
	}
	if got.Foreground == nil || got.Foreground.Name != "vim" || !strPtrIs(got.Foreground.Path, "/usr/bin/vim") {
		t.Fatalf("local foreground = %+v, want vim with path", got.Foreground)
	}
	if got.LastExit != nil {
		t.Fatalf("live terminal last_exit = %+v, want nil", got.LastExit)
	}

	// 2. Remote child.Name is root command ("bash"), not foreground ("top"), and does not probe local Procs.
	gotRemote := callProc(remoteSID, remoteBID)
	if gotRemote.Child == nil || gotRemote.Child.Name != "bash" || gotRemote.Child.Path != nil {
		t.Fatalf("remote child = %+v, want name=bash path=nil", gotRemote.Child)
	}

	// 3. LastExit: non-zero exit code sets Error; signal-only exit sets LastExit with ExitCode=-1 and signal Error.
	code42 := 42
	fs.UpdateTerminal(localAddr, func(term *hcctl.Terminal) {
		term.ExitCode = &code42
		term.Signal = ""
	})
	got42 := callProc(localSID, localBID)
	if got42.LastExit == nil || got42.LastExit.ExitCode != 42 || !strPtrIs(got42.LastExit.Error, "exit status 42") {
		t.Fatalf("last_exit for exit 42 = %+v, want exit_code=42 error='exit status 42'", got42.LastExit)
	}

	code0 := 0
	fs.UpdateTerminal(localAddr, func(term *hcctl.Terminal) {
		term.ExitCode = &code0
		term.Signal = ""
	})
	got0 := callProc(localSID, localBID)
	if got0.LastExit == nil || got0.LastExit.ExitCode != 0 || got0.LastExit.Error != nil {
		t.Fatalf("last_exit for exit 0 = %+v, want exit_code=0 error=nil", got0.LastExit)
	}

	fs.UpdateTerminal(localAddr, func(term *hcctl.Terminal) {
		term.ExitCode = nil
		term.Signal = "SIGTERM"
	})
	gotSig := callProc(localSID, localBID)
	if gotSig.LastExit == nil || gotSig.LastExit.ExitCode != -1 || !strPtrIs(gotSig.LastExit.Error, "signal SIGTERM") {
		t.Fatalf("last_exit for signal SIGTERM = %+v, want exit_code=-1 error='signal SIGTERM'", gotSig.LastExit)
	}

	code143 := 143
	fs.UpdateTerminal(localAddr, func(term *hcctl.Terminal) {
		term.ExitCode = &code143
		term.Signal = "SIGTERM"
	})
	gotCodeSig := callProc(localSID, localBID)
	if gotCodeSig.LastExit == nil || gotCodeSig.LastExit.ExitCode != 143 || !strPtrIs(gotCodeSig.LastExit.Error, "signal SIGTERM") {
		t.Fatalf("last_exit for exit 143 + signal SIGTERM = %+v, want exit_code=143 error='signal SIGTERM'", gotCodeSig.LastExit)
	}

	// Simulate Watch active (cached world) when freshTerminal fetches a newly finished terminal with Reason.
	b.watching.Store(true)
	fs.UpdateTerminal(localAddr, func(term *hcctl.Terminal) {
		term.State = "finished"
		term.ExitCode = nil
		term.Signal = ""
		term.Reason = "spawn failed"
	})
	gotReason := callProc(localSID, localBID)
	if gotReason.LastExit == nil || gotReason.LastExit.ExitCode != -1 || !strPtrIs(gotReason.LastExit.Error, "spawn failed") {
		t.Fatalf("last_exit for finished reason = %+v, want exit_code=-1 error='spawn failed'", gotReason.LastExit)
	}
}
