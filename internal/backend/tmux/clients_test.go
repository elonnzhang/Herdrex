package tmux

import (
	"context"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// sharedWindow starts a fake tmux with one window, whose own window-size is
// smallest, and a Backend that sees a native client on it.
func sharedWindow(t *testing.T) (*tmuxctl.FakeServer, *Backend, tmuxctl.SpawnResult) {
	t.Helper()
	fake := tmuxctl.NewFakeServer()
	res, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.SetOption(t.Context(), "window", res.WindowID, "window-size", "smallest"); err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.natives[res.WindowID] = nativeUse{at: time.Now().Add(-time.Minute), focused: true}
	return fake, b, res
}

func windowSize(t *testing.T, fake *tmuxctl.FakeServer, win string) (string, [2]int) {
	t.Helper()
	own, err := fake.WindowOption(t.Context(), win, "window-size")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := fake.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range snap.Windows {
		if w.ID == win {
			return own, [2]int{w.Width, w.Height}
		}
	}
	t.Fatalf("no window %s", win)
	return "", [2]int{}
}

func TestSizeGoesToTheSideUsedLast(t *testing.T) {
	fake, b, res := sharedWindow(t)
	win := res.WindowID
	b.rexWant[win] = [2]int{160, 45}

	b.usedByRex(t.Context(), win)
	if own, size := windowSize(t, fake, win); own != "manual" || size != [2]int{160, 45} {
		t.Fatalf("after Rex input: window-size %q, size %v; want manual, 160x45", own, size)
	}

	b.natives[win] = nativeUse{at: time.Now().Add(time.Second), focused: true} // a key in the native client
	if !b.arbitrate(t.Context(), win) {
		t.Fatal("arbitrate after a native key changed nothing")
	}
	if own, _ := windowSize(t, fake, win); own != "smallest" {
		t.Fatalf("after a native key: window-size %q, want its own smallest back", own)
	}
	if len(b.holds) != 0 {
		t.Fatalf("holds = %v after the native client took the window", b.holds)
	}

	b.natives[win] = nativeUse{at: time.Now().Add(-time.Minute), focused: true}
	b.usedByRex(t.Context(), win)
	b.releaseHolds(t.Context())
	if own, _ := windowSize(t, fake, win); own != "smallest" {
		t.Fatalf("after releaseHolds: window-size %q, want smallest", own)
	}
}

func TestSizeGoesToTheFocusedSide(t *testing.T) {
	fake, b, res := sharedWindow(t)
	win := res.WindowID
	b.rexWant[win] = [2]int{160, 45}
	b.rexUsed[win] = time.Now().Add(-time.Minute)
	sideIs := func(want, why string) {
		t.Helper()
		b.arbitrate(t.Context(), win)
		if own, _ := windowSize(t, fake, win); own != want {
			t.Fatalf("%s: window-size %q, want %q", why, own, want)
		}
	}

	b.natives[win] = nativeUse{at: time.Now(), focused: true}
	sideIs("smallest", "the native terminal got the focus")
	b.natives[win] = nativeUse{at: time.Now(), focused: false}
	sideIs("manual", "the native terminal lost the focus")
	b.natives[win] = nativeUse{at: time.Now(), focused: true}
	sideIs("smallest", "the native terminal got the focus back")
	b.natives[win] = nativeUse{at: time.Now().Add(-nativeIdle - time.Second), focused: true}
	b.rexUsed[win] = time.Now().Add(-time.Hour)
	sideIs("manual", "the focused native terminal was left alone")
}

func TestAKeyInAnUnfocusedTerminalLeavesTheWindowToRex(t *testing.T) {
	fake, b, res := sharedWindow(t)
	win := res.WindowID
	b.rexWant[win] = [2]int{160, 45}
	b.rexUsed[win] = time.Now().Add(-time.Minute)
	// One terminal was just left for Rex.app; the other, which reports no
	// focus, was last used before Rex.
	b.natives = nativeUses([]tmuxctl.Client{
		{Window: win, Activity: time.Now().Unix()},
		{Window: win, Activity: time.Now().Add(-3 * time.Minute).Unix(), Focused: true},
		{Window: win, Activity: time.Now().Unix(), Focused: true, Control: true},
	})
	b.arbitrate(t.Context(), win)
	if own, size := windowSize(t, fake, win); own != "manual" || size != [2]int{160, 45} {
		t.Fatalf("window-size %q, size %v; want Rex's manual 160x45", own, size)
	}
}

// countResizes counts the windows the backend resizes itself.
type countResizes struct {
	tmuxctl.Driver
	n atomic.Int32
}

func (d *countResizes) ResizeWindow(ctx context.Context, id string, cols, rows uint16) error {
	d.n.Add(1)
	return d.Driver.ResizeWindow(ctx, id, cols, rows)
}

func TestBlocksOfAWindowResizeItOnce(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	right, err := fake.SplitWindow(t.Context(), tmuxctl.SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 50})
	if err != nil {
		t.Fatal(err)
	}
	below, err := fake.SplitWindow(t.Context(), tmuxctl.SpawnParams{TargetPane: right.PaneID, Percent: 50})
	if err != nil {
		t.Fatal(err)
	}
	d := &countResizes{Driver: fake}
	b := New(d, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", a.SessionID)
	// Rex sizes each block of a window that grew, one after another.
	for pane, s := range map[string][2]uint16{a.PaneID: {90, 50}, right.PaneID: {89, 24}, below.PaneID: {89, 25}} {
		bt := backend.BlockTarget{SessionID: sid, BlockID: b.IDs.Rex("block", pane)}
		if _, err := b.ApplyBlockSize(t.Context(), bt, backend.Size{Cols: s[0], Rows: s[1]}); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); d.n.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(3 * resizeMax)
	if n := d.n.Load(); n != 1 {
		t.Fatalf("the window was resized %d times; want once", n)
	}
	if c, r := fake.WindowSize(a.WindowID); c != 180 || r != 50 {
		t.Fatalf("window size = %dx%d; want 180x50", c, r)
	}
}

func TestTargetWindowSizeFitsSmallerCrossAxis(t *testing.T) {
	// Horizontal(A, Vertical(B, C)): in Rex each block has its own header and
	// card gap, so two stacked blocks on the right fit fewer total rows
	// (23 + 1 + 23 = 47) than the single full-height block on the left (49).
	// Using max(49, 47) = 49 makes tmux give B and C 24 rows each, clipping
	// the bottom row of both cards.
	hv := &tmuxctl.LayoutCell{
		Direction: "horizontal",
		Ratio:     0.5,
		Before:    &tmuxctl.LayoutCell{PaneID: "%1"},
		After: &tmuxctl.LayoutCell{
			Direction: "vertical",
			Ratio:     0.5,
			Before:    &tmuxctl.LayoutCell{PaneID: "%2"},
			After:     &tmuxctl.LayoutCell{PaneID: "%3"},
		},
	}
	cols, rows, ok := targetWindowSize(hv, map[string]backend.Size{
		"%1": {Cols: 90, Rows: 49},
		"%2": {Cols: 90, Rows: 23},
		"%3": {Cols: 90, Rows: 23},
	})
	if !ok || cols != 181 || rows != 47 {
		t.Fatalf("horizontal/vertical targetWindowSize = (%d, %d, %v); want (181, 47, true)", cols, rows, ok)
	}

	// Symmetric vertical/horizontal split: two side-by-side blocks on the
	// bottom fit fewer total columns (89 + 1 + 89 = 179) than the single
	// full-width block on top (182).
	vh := &tmuxctl.LayoutCell{
		Direction: "vertical",
		Ratio:     0.5,
		Before:    &tmuxctl.LayoutCell{PaneID: "%1"},
		After: &tmuxctl.LayoutCell{
			Direction: "horizontal",
			Ratio:     0.5,
			Before:    &tmuxctl.LayoutCell{PaneID: "%2"},
			After:     &tmuxctl.LayoutCell{PaneID: "%3"},
		},
	}
	cols, rows, ok = targetWindowSize(vh, map[string]backend.Size{
		"%1": {Cols: 182, Rows: 23},
		"%2": {Cols: 89, Rows: 23},
		"%3": {Cols: 89, Rows: 23},
	})
	if !ok || cols != 179 || rows != 47 {
		t.Fatalf("vertical/horizontal targetWindowSize = (%d, %d, %v); want (179, 47, true)", cols, rows, ok)
	}
}

func TestSplitPanesNeverExceedDesiredRowsInRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	srv, err := tmuxctl.StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := tmuxctl.NewCLIDriver(srv.Target)
	a, err := d.NewSession(ctx, tmuxctl.SpawnParams{SessionName: "fit", Width: 181, Height: 49, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	top, err := d.SplitWindow(ctx, tmuxctl.SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 50, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := d.SplitWindow(ctx, tmuxctl.SpawnParams{TargetPane: top.PaneID, Percent: 50, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	b := New(d, srv.Target.Label())
	t.Cleanup(b.Close)
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", a.SessionID)
	want := map[string]backend.Size{
		a.PaneID:   {Cols: 90, Rows: 49, CellWidthPx: 16, CellHeightPx: 35},
		top.PaneID: {Cols: 90, Rows: 23, CellWidthPx: 16, CellHeightPx: 35},
		bot.PaneID: {Cols: 90, Rows: 23, CellWidthPx: 16, CellHeightPx: 35},
	}
	for pane, sz := range want {
		bt := backend.BlockTarget{SessionID: sid, BlockID: b.IDs.Rex("block", pane)}
		if _, err := b.ApplyBlockSize(ctx, bt, sz); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.flushResize(ctx, a.WindowID); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Panes {
		sz, ok := want[p.ID]
		if !ok {
			continue
		}
		if p.Width > int(sz.Cols) || p.Height > int(sz.Rows) {
			t.Errorf("pane %s got %dx%d, exceeds desired %dx%d", p.ID, p.Width, p.Height, sz.Cols, sz.Rows)
		}
	}
	if gotW, gotH := snap.Windows[0].Width, snap.Windows[0].Height; gotW != 181 || gotH != 47 {
		t.Fatalf("tmux window = %dx%d; want 181x47", gotW, gotH)
	}
}

func TestZoomedPaneSizesWindowDirectly(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	right, err := fake.SplitWindow(t.Context(), tmuxctl.SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 50})
	if err != nil {
		t.Fatal(err)
	}
	below, err := fake.SplitWindow(t.Context(), tmuxctl.SpawnParams{TargetPane: right.PaneID, Percent: 50})
	if err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", a.SessionID)
	apply := func(pane string, cols, rows uint16) {
		t.Helper()
		bt := backend.BlockTarget{SessionID: sid, BlockID: b.IDs.Rex("block", pane)}
		if _, err := b.ApplyBlockSize(t.Context(), bt, backend.Size{Cols: cols, Rows: rows, CellWidthPx: 16, CellHeightPx: 35}); err != nil {
			t.Fatal(err)
		}
	}
	apply(a.PaneID, 90, 49)
	apply(right.PaneID, 90, 23)
	apply(below.PaneID, 90, 23)
	if _, err := b.flushResize(t.Context(), a.WindowID); err != nil {
		t.Fatal(err)
	}
	if c, r := fake.WindowSize(a.WindowID); c != 181 || r != 47 {
		t.Fatalf("unzoomed window = %dx%d; want 181x47", c, r)
	}

	// Zoom below and resize the zoomed block to a smaller Rex window (120x30):
	// hidden siblings' stale sizes must not hold the window at 181x47 or expand it.
	if err := fake.SetZoom(t.Context(), a.WindowID, below.PaneID, true); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	apply(below.PaneID, 120, 30)
	if _, err := b.flushResize(t.Context(), a.WindowID); err != nil {
		t.Fatal(err)
	}
	if c, r := fake.WindowSize(a.WindowID); c != 120 || r != 30 {
		t.Fatalf("zoomed window = %dx%d; want 120x30", c, r)
	}

	// Unzoom and resize below back to its tiled size: window returns to 181x47.
	if err := fake.SetZoom(t.Context(), a.WindowID, below.PaneID, false); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	apply(below.PaneID, 90, 23)
	if _, err := b.flushResize(t.Context(), a.WindowID); err != nil {
		t.Fatal(err)
	}
	if c, r := fake.WindowSize(a.WindowID); c != 181 || r != 47 {
		t.Fatalf("restored window = %dx%d; want 181x47", c, r)
	}
}

func TestWindowResizeDoesNotOscillateSplitRatio(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	srv, err := tmuxctl.StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := tmuxctl.NewCLIDriver(srv.Target)

	// Reproduce the exact 173x50 layout (%0=38x50 | (%1=134x24 / %2=134x25))
	// where growing the window by 1 column to 174x50 causes tmux to give the
	// extra column to %0 (38->39) and shift the raw integer ratio from
	// 38/172 (0.220930) to 39/173 (0.225434).
	a, err := d.NewSession(ctx, tmuxctl.SpawnParams{SessionName: "osc", Width: 173, Height: 50, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	top, err := d.SplitWindow(ctx, tmuxctl.SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 78, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := d.SplitWindow(ctx, tmuxctl.SpawnParams{TargetPane: top.PaneID, Percent: 50, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ResizePane(ctx, a.PaneID, "x", 38); err != nil {
		t.Fatal(err)
	}
	if err := d.RenameWindow(ctx, a.WindowID, "osc"); err != nil {
		t.Fatal(err)
	}
	for id, lbl := range map[string]string{a.PaneID: "left", top.PaneID: "top", bot.PaneID: "bot"} {
		if err := d.SetOption(ctx, "pane", id, "@rex_label", lbl); err != nil {
			t.Fatal(err)
		}
	}

	b := New(d, srv.Target.Label())
	t.Cleanup(b.Close)
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", a.SessionID)
	rootRatio := func() float64 {
		t.Helper()
		v, err := b.view(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		return v.Windows[0].Layers[0].Layout.Split.Ratio
	}
	beforeRatio := rootRatio()
	beforeRev := b.rev(a.SessionID)

	// Rex asks for %0=38x51, %1=135x24, %2=135x25 -> window resizes 173x50 -> 174x50.
	// Order a -> top -> bot so left's size is recorded before the 20ms settle timer can fire.
	for _, item := range []struct {
		pane string
		sz   backend.Size
	}{
		{a.PaneID, backend.Size{Cols: 38, Rows: 51, CellWidthPx: 16, CellHeightPx: 35}},
		{top.PaneID, backend.Size{Cols: 135, Rows: 24, CellWidthPx: 16, CellHeightPx: 35}},
		{bot.PaneID, backend.Size{Cols: 135, Rows: 25, CellWidthPx: 16, CellHeightPx: 35}},
	} {
		bt := backend.BlockTarget{SessionID: sid, BlockID: b.IDs.Rex("block", item.pane)}
		if _, err := b.ApplyBlockSize(ctx, bt, item.sz); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.flushResize(ctx, a.WindowID); err != nil {
		t.Fatal(err)
	}
	afterRatio := rootRatio()
	if afterRatio != beforeRatio {
		t.Fatalf("root split ratio drifted on 1-col window resize: %.6f -> %.6f (causes Rex<->tmux oscillation)", beforeRatio, afterRatio)
	}
	if afterRev := b.rev(a.SessionID); afterRev != beforeRev {
		t.Fatalf("session revision bumped on 1-col window resize: %d -> %d", beforeRev, afterRev)
	}

	// An explicit pane resize at the same window size must still propagate to Rex.
	if err := d.ResizePane(ctx, a.PaneID, "x", 60); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rootRatio(); got < 0.33 || got > 0.36 {
		t.Fatalf("root split ratio after explicit resize-pane = %.6f; want ~0.347 (60/173)", got)
	}
}

func TestApplyBlockSizeReportsOnlyARealSize(t *testing.T) {
	fake, b, res := sharedWindow(t)
	b.natives[res.WindowID] = nativeUse{at: time.Now().Add(time.Hour), focused: true} // the native client was used last
	target := backend.BlockTarget{SessionID: b.IDs.Rex("session", res.SessionID), BlockID: b.IDs.Rex("block", res.PaneID)}
	_, before := windowSize(t, fake, res.WindowID)
	// apply gives the window the size at once, rather than a moment later.
	apply := func(cols, rows uint16) bool {
		t.Helper()
		if changed, err := b.ApplyBlockSize(t.Context(), target, backend.Size{Cols: cols, Rows: rows, CellWidthPx: 8, CellHeightPx: 16}); err != nil || changed {
			t.Fatalf("ApplyBlockSize = %v, %v; want the resize queued", changed, err)
		}
		changed, err := b.flushResize(t.Context(), res.WindowID)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}

	if changed := apply(160, 45); changed {
		t.Fatalf("resize changed the window while the native client holds it")
	}
	if _, size := windowSize(t, fake, res.WindowID); size != before {
		t.Fatalf("size %v; want no change from %v while the native client holds the window", size, before)
	}

	b.natives[res.WindowID] = nativeUse{at: time.Now().Add(-time.Minute), focused: true}
	if changed := apply(150, 40); !changed {
		t.Fatalf("resize did not change the window once Rex was used last")
	}
	if _, size := windowSize(t, fake, res.WindowID); size != [2]int{150, 40} {
		t.Fatalf("size %v; want 150x40 once Rex was used last", size)
	}
}

func TestHublessResizeHoldReleasedWhenHubOpens(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	res, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", res.SessionID)
	bid := b.IDs.Rex("block", res.PaneID)
	target := backend.BlockTarget{SessionID: sid, BlockID: bid}

	// 1. Resize before any hub is open: uses ResizeWindow (window-size=manual) and records a hold.
	if _, err := b.ApplyBlockSize(t.Context(), target, backend.Size{Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.flushResize(t.Context(), res.WindowID); err != nil {
		t.Fatal(err)
	}
	if opt, size := windowSize(t, fake, res.WindowID); opt != "manual" || size != [2]int{120, 40} {
		t.Fatalf("after hubless resize: opt=%q size=%v, want manual 120x40", opt, size)
	}

	// 2. Open a session hub, then resize again: hold must be released so refresh-client -C resizes the window.
	h, err := b.acquireHub(t.Context(), res.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.releaseHub(h)
	if _, err := b.ApplyBlockSize(t.Context(), target, backend.Size{Cols: 100, Rows: 32}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.flushResize(t.Context(), res.WindowID); err != nil {
		t.Fatal(err)
	}
	if opt, size := windowSize(t, fake, res.WindowID); opt != "" || size != [2]int{100, 32} {
		t.Fatalf("after hub resize: opt=%q size=%v, want unset 100x32", opt, size)
	}

	// 3. Bracketed paste uses Driver/Stream Paste directly and strips NULs/ESCs.
	fake.WriteOutput(res.PaneID, []byte("\x1b[?2004h"))
	if err := b.writeTerminalPaste(t.Context(), res.PaneID, "hi\x00\x1bthere\nline2"); err != nil {
		t.Fatal(err)
	}
	if got := string(fake.Input(res.PaneID)); got != "\x1b[200~hithere\nline2\x1b[201~" {
		t.Fatalf("pasted = %q", got)
	}
}
