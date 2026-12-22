package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func TestSanitizeSessionNameLeadingDash(t *testing.T) {
	for in, want := range map[string]string{"-x": "session-x", "-": "session-", "": "session", "a-b": "a-b", "a.b": "a_b"} {
		if got := sanitizeTmuxSessionName(in); got != want {
			t.Errorf("sanitizeTmuxSessionName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEmptyOutputIsNoResize(t *testing.T) {
	v := newViewer()
	v.push(nil)
	v.push([]byte{})
	v.resized(0, 0)
	v.push([]byte("x"))
	if c := <-v.out; !c.resize || c.cols != 0 {
		t.Fatalf("first chunk = %+v; want the resize, the empty output dropped", c)
	}
	if c := <-v.out; c.resize || string(c.data) != "x" {
		t.Fatalf("second chunk = %+v", c)
	}
	if len(v.out) != 0 {
		t.Fatalf("%d chunks left", len(v.out))
	}
}

// A stream of the session opened again gets a monitor of its own: the one
// of the closed stream reads nothing more.
func TestMonitorFollowsTheReopenedHub(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	res, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	if err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	block := b.IDs.Rex("block", res.PaneID)
	h1, err := b.acquireHub(t.Context(), res.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	v1 := newViewer()
	m1, err := b.attachMonitor(t.Context(), h1, res.PaneID, block, v1)
	if err != nil {
		t.Fatal(err)
	}
	h1.conn.Close()
	<-h1.conn.Done()
	for deadline := time.Now().Add(time.Second); b.hubFor(res.SessionID) != nil && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	h2, err := b.acquireHub(t.Context(), res.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.releaseHub(h2)
	if h2 == h1 {
		t.Fatal("the closed hub came back")
	}
	v2 := newViewer()
	m2, err := b.attachMonitor(t.Context(), h2, res.PaneID, block, v2)
	if err != nil {
		t.Fatal(err)
	}
	defer b.detachMonitor(m2, v2)
	if m2 == m1 || m2.hub != h2 {
		t.Fatal("the monitor of the closed hub was joined")
	}
	select {
	case n := <-v1.notices:
		if n.kind != noticeClosed {
			t.Fatalf("old viewer got %v", n.kind)
		}
	default:
		t.Fatal("the old monitor's viewer was not told to reconnect")
	}
	fake.WriteOutput(res.PaneID, []byte("\x1b[?1000h"))
	if m2.mouseMode().Level != 1000 {
		t.Fatal("the new monitor does not read the pane")
	}
}

// failSetOption fails the window-size option with "can't find window".
type failSetOption struct {
	tmuxctl.Driver
	calls int
}

func (d *failSetOption) SetOption(ctx context.Context, scope, target, key, val string) error {
	if key == "window-size" {
		d.calls++
		return errors.New("tmux set-option: can't find window: " + target)
	}
	return d.Driver.SetOption(ctx, scope, target, key, val)
}

func TestHoldOfAClosedWindowIsDropped(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	w2, err := fake.NewWindow(t.Context(), tmuxctl.SpawnParams{SessionID: a.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	d := &failSetOption{Driver: fake}
	b := New(d, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.holds[w2.WindowID] = sizeHold{size: [2]int{100, 30}}
	b.rexWant[w2.WindowID] = [2]int{100, 30}
	b.rexUsed[w2.WindowID] = time.Now()
	if b.releaseWindowHold(t.Context(), w2.WindowID) {
		t.Fatal("released a hold whose window-size failed")
	}
	if _, held := b.holds[w2.WindowID]; held {
		t.Fatal("the hold of a window tmux cannot find stayed")
	}
	b.holds[w2.WindowID] = sizeHold{size: [2]int{100, 30}}
	if err := fake.KillWindow(t.Context(), w2.WindowID); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, held := b.holds[w2.WindowID]; held {
		t.Fatal("the refresh kept the hold of a closed window")
	}
	if _, ok := b.rexWant[w2.WindowID]; ok {
		t.Fatal("the refresh kept the size Rex wanted for a closed window")
	}
	if _, ok := b.rexUsed[w2.WindowID]; ok {
		t.Fatal("the refresh kept when Rex used a closed window")
	}
	b.Close()
	if d.calls != 1 {
		t.Fatalf("window-size set %d times; want once", d.calls)
	}
}

func TestTerminalProcessUserID(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	f := newFixture(t, fake, "fake")
	snap, _ := fake.Snapshot(t.Context())
	var list backend.SessionListResult
	f.must(t, "session.list", nil, &list)
	sid := list.Sessions[0].SessionID
	bid := f.b.IDs.Rex("block", snap.Panes[0].ID)
	var res json.RawMessage
	f.must(t, "com.superlogical.terminal.process", map[string]any{"session_id": sid, "block_id": bid}, &res)
	var got struct {
		Child *struct {
			UserID *int64  `json:"user_id"`
			User   *string `json:"user"`
			Name   string  `json:"name"`
		} `json:"child"`
	}
	if err := json.Unmarshal(res, &got); err != nil {
		t.Fatal(err)
	}
	// The fake reports no pid, so there is no child; the uid follows Files.
	if got.Child != nil && (got.Child.UserID == nil || *got.Child.UserID != int64(os.Getuid())) {
		t.Fatalf("child = %+v", got.Child)
	}
	if uid := f.b.localUID(); uid != os.Getuid() {
		t.Fatalf("local uid = %d", uid)
	}
	f.b.Files = backend.LocalFiles{}
	if uid := f.b.localUID(); uid != 0 {
		t.Fatalf("remote uid = %d; want 0", uid)
	}
}

func TestProcessChangedHasAUserID(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "a"})
	bs, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "b"})
	f := newFixture(t, fake, "fake")
	asid, bsid := f.b.IDs.Rex("session", a.SessionID), f.b.IDs.Rex("session", bs.SessionID)
	f.must(t, "session.attach_all", map[string]any{"event_scope": "all"}, nil)
	block := f.b.IDs.Rex("block", bs.PaneID)
	// A new process in the pane, then the pane's window to the other session.
	f.b.emitProcessChanged(bsid, block, bs.PaneID, tmuxctl.Pane{PID: 77, CurrentCommand: "vim", CurrentPath: "/tmp"})
	f.must(t, "session.transfer_window", map[string]any{"session_id": bsid, "window_id": f.b.IDs.Rex("window", bs.WindowID), "to_session_id": asid}, nil)
	ev := f.ev.wait(t, "block_event/process_changed", `"generation":2`)
	for _, want := range []string{`"user_id":` + itoa(os.Getuid())} {
		if !strings.Contains(string(ev.payload), want) {
			t.Fatalf("process_changed = %s; want %s", ev.payload, want)
		}
	}
	// Native Rex reports the moved block's process with the next generation.
	for deadline := time.Now().Add(5 * time.Second); f.ev.count("block_event/process_changed", `"generation":3`) < 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the session the block moved to did not hear of its process")
		}
	}
	if n := f.ev.count("block_event/process_changed", `"user_id":null`); n != 0 {
		t.Fatalf("%d process_changed with a null user_id", n)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// failSplit fails every split after the first.
type failSplit struct {
	tmuxctl.Driver
	n int
}

func (d *failSplit) SplitWindow(ctx context.Context, p tmuxctl.SpawnParams) (tmuxctl.SpawnResult, error) {
	d.n++
	if d.n > 1 {
		return tmuxctl.SpawnResult{}, errors.New("tmux split-window: no space for new pane")
	}
	return d.Driver.SplitWindow(ctx, p)
}

func TestFailedNewSplitLeavesNothing(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	f := newFixture(t, &failSplit{Driver: fake}, "fake")
	sid := f.b.IDs.Rex("session", a.SessionID)
	themed := func(label string) map[string]any {
		return map[string]any{"block": map[string]any{"flavor": "shell", "label": label, "theme": map[string]any{"background": "#000000"}}}
	}
	layout := map[string]any{"split": map[string]any{"direction": "vertical", "ratio": 0.5,
		"before": themed("x"), "after": map[string]any{"split": map[string]any{"direction": "horizontal", "before": themed("y"), "after": themed("z")}}}}
	err := f.call(t, "session.new_split", map[string]any{"session_id": sid, "anchor_id": f.b.IDs.Rex("block", a.PaneID),
		"direction": "horizontal", "side": "after", "layout": layout}, nil)
	if err == nil {
		t.Fatal("the split that could not be made succeeded")
	}
	snap, _ := fake.Snapshot(t.Context())
	if len(snap.Panes) != 1 {
		t.Fatalf("%d panes left; want the anchor alone", len(snap.Panes))
	}
	f.b.mu.Lock()
	n := len(f.b.themes)
	f.b.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d themes left", n)
	}
}

func TestResolveKeepsAFloatWhoseWindowMoved(t *testing.T) {
	snap := tmuxctl.Snapshot{
		Sessions: []tmuxctl.Session{{ID: "$0", Name: "a"}, {ID: "$1", Name: "b"}},
		Windows: []tmuxctl.Window{
			{ID: "@1", SessionID: "$0", Index: 0, RexWinKey: "K"},
			{ID: "@2", SessionID: "$1", Index: 0},
			{ID: "@3", SessionID: "$1", Index: 1},                  // the float, moved before its window
			{ID: "@4", SessionID: "$1", Index: 2, RexWinKey: "@2"}, // a copy of @2's key
		},
		Panes: []tmuxctl.Pane{
			{ID: "%1", SessionID: "$0", WindowID: "@1"},
			{ID: "%2", SessionID: "$1", WindowID: "@2"},
			{ID: "%3", SessionID: "$1", WindowID: "@3", FloatParent: "K"},
			{ID: "%4", SessionID: "$1", WindowID: "@4"},
		},
	}
	w := Resolve(snap, "")
	for _, s := range w.Sessions {
		for _, win := range s.Windows {
			if win.AutoDockedPane != "" {
				t.Fatalf("window %s docks %s while its parent is in another session", win.Key, win.AutoDockedPane)
			}
		}
	}
	if w.ByAddr["%4"] == nil || w.ByTmuxWin["@4"] == nil || w.ByTmuxWin["@4"].Key == "@2" {
		t.Fatalf("the window with a taken key was dropped or shares it: %+v", w.ByTmuxWin["@4"])
	}
	if w.ByAddr["%2"] == nil || w.ByWin["@2"].TmuxID != "@2" {
		t.Fatal("the window that had the key first lost it")
	}
	// Once the parent is gone everywhere, the float docks.
	snap.Panes = snap.Panes[1:]
	snap.Windows = snap.Windows[1:]
	snap.Sessions = snap.Sessions[1:]
	if win := Resolve(snap, "").ByTmuxWin["@3"]; win == nil || win.AutoDockedPane != "%3" || win.Key != "K" {
		t.Fatalf("orphan float = %+v", win)
	}
}

func TestBumpOfAGoneSession(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	b := New(fake, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rev := b.bump("$99"); rev != 0 {
		t.Fatalf("bump of a gone session = %d", rev)
	}
	if rev := b.rev("$99"); rev != 0 {
		t.Fatal("bump kept a revision for a gone session")
	}
}

func TestCloseStopsResizes(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	res, _ := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main"})
	fake.SetOption(t.Context(), "window", res.WindowID, "window-size", "smallest")
	b := New(fake, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if err := b.holdWindow(t.Context(), res.WindowID, [2]int{100, 30}, true, false); err != nil {
		t.Fatal(err)
	}
	b.queueResize(res.WindowID, res.PaneID)
	if own, _ := fake.WindowOption(t.Context(), res.WindowID, "window-size"); own != "smallest" {
		t.Fatalf("window-size after Close = %q", own)
	}
	if len(b.pending) != 0 || len(b.holds) != 0 {
		t.Fatalf("pending %v holds %v after Close", b.pending, b.holds)
	}
}

func TestRenderInitialSnapshotPreservesSpaceBeforeCursor(t *testing.T) {
	capt := tmuxctl.PaneCapture{
		Width:         40,
		Height:        5,
		CursorX:       2,
		CursorY:       0,
		CursorVisible: true,
		NormalVisible: [][]byte{[]byte("#"), nil, nil, nil, nil},
	}
	got := renderInitialSnapshot(capt)
	// Must write the 2 spaces up to CursorX before overwriting with "#", without
	// padding empty cells to the right of CursorX out to Width.
	wantSeq := []byte("\x1b[1;1H  \x1b[1;1H#\x1b[0m")
	if !bytes.Contains(got, wantSeq) {
		t.Fatalf("renderInitialSnapshot did not pre-fill cursor-row space before text:\ngot:  %q\nwant: %q", got, wantSeq)
	}
	if bytes.Contains(got, bytes.Repeat([]byte(" "), 10)) {
		t.Fatalf("renderInitialSnapshot padded beyond CursorX: %q", got)
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		return
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv, err := tmuxctl.StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := tmuxctl.NewCLIDriver(srv.Target)

	payload := filepath.Join(t.TempDir(), "snap")
	if err := os.WriteFile(payload, append(got, []byte("btop")...), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := d.NewSession(ctx, tmuxctl.SpawnParams{
		SessionName: "snap",
		Width:       40,
		Height:      5,
		Argv:        []string{"sh", "-c", "stty raw -echo; cat " + tmuxctl.ShellQuote(payload) + "; exec sleep 60"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "btop") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replayed snapshot never rendered btop")
		}
	}
	if err := d.ResizeWindow(ctx, a.WindowID, 30, 5); err != nil {
		t.Fatal(err)
	}
	if err := d.ResizeWindow(ctx, a.WindowID, 40, 5); err != nil {
		t.Fatal(err)
	}
	screen, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(screen, "# btop") {
		t.Fatalf("replayed screen lost space before btop: %q", screen)
	}
}

func TestRenderInitialSnapshotPreservesCarriedSGR(t *testing.T) {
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

	// Pane A: scroll a black-background normal line into history, then enter
	// the alternate screen and paint 3 full-width black-background rows (as
	// btop does). tmux's capture-pane -e carries SGR across lines and across
	// history->screen unless screen is captured separately and paint avoids
	// injecting \x1b[0m between rows.
	src, err := d.NewSession(ctx, tmuxctl.SpawnParams{
		SessionName: "sgrsrc",
		Width:       12,
		Height:      4,
		Argv:        []string{"sh", "-c", `printf '\033[48;2;0;0;0mHHHHHHHHHHHH\r\n\r\n\r\n\r\n\033[?1049h\033[H\033[38;2;255;255;255m\033[48;2;0;0;0m111111111111\033[2;1H222222222222\033[3;1H333333333333'; exec sleep 60`},
	})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, src.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "333333333333") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("source pane never rendered alt screen rows")
		}
	}

	conn, err := d.OpenSessionStream(ctx, src.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	capt, unsub, err := conn.SubscribeAndCapture(ctx, src.PaneID, func([]byte) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	if !capt.AlternateOn {
		t.Fatalf("expected AlternateOn=true, got %+v", capt)
	}

	snapBytes := renderInitialSnapshot(capt)
	payload := filepath.Join(t.TempDir(), "alt.snap")
	if err := os.WriteFile(payload, snapBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	dst, err := d.NewSession(ctx, tmuxctl.SpawnParams{
		SessionName: "sgrdst",
		Width:       12,
		Height:      4,
		Argv:        []string{"sh", "-c", "stty raw -echo; cat " + tmuxctl.ShellQuote(payload) + "; exec sleep 60"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, dst.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "333333333333") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replayed pane never rendered alt screen rows")
		}
	}

	want, err := d.FormatPane(ctx, src.PaneID, true, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.FormatPane(ctx, dst.PaneID, true, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("replayed alt-screen SGR lost carried attributes:\ngot:  %q\nwant: %q", got, want)
	}
}
