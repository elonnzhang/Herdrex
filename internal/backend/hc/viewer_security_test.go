package hc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// liveTerminalAddrs is the sorted addresses of the live hc terminals.
func liveTerminalAddrs(t *testing.T, b *Backend) []string {
	t.Helper()
	list, err := b.HC.List(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	addrs := make([]string, len(list.Terminals))
	for i, term := range list.Terminals {
		addrs[i] = term.CanonicalAddress()
	}
	slices.Sort(addrs)
	return addrs
}

// Unexported bridge state, for checking a failed create rolled back.
func bridgeStateJSON(t *testing.T, b *Backend) string {
	t.Helper()
	type state struct {
		Wins     map[string]*windowState
		Active   map[string]string
		AddrBorn map[string]time.Duration
		WinBorn  map[string]time.Duration
		SessBorn map[string]time.Duration
	}
	b.mu.Lock()
	s := state{b.wins, b.active, b.addrBorn, b.winBorn, b.sessBorn}
	data, err := json.Marshal(s)
	b.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A viewer is only an hc terminal with the viewer label whose control socket
// is a .sock directly in the backend's private ViewerDir, on the machine
// Herdrex runs on. Crafted labels, remote terminals and sockets elsewhere are
// ordinary shells.
func TestViewerSocketRejectsCraftedAndRemoteLabels(t *testing.T) {
	r := newViewerRig(t)
	if err := os.MkdirAll(r.b.ViewerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r.fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	cases := []struct {
		name   string
		term   hcctl.Terminal
		remote bool
	}{
		{
			name: "outside viewer dir",
			term: hcctl.Terminal{Name: "crafted-outside", CWD: "/tmp/projA",
				Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: "/tmp/evil.sock"}},
		},
		{
			name: "wrong suffix",
			term: hcctl.Terminal{Name: "crafted-suffix", CWD: "/tmp/projA",
				Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: filepath.Join(r.b.ViewerDir, "viewer.txt")}},
		},
		{
			name: "nested",
			term: hcctl.Terminal{Name: "crafted-nested", CWD: "/tmp/projA",
				Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: filepath.Join(r.b.ViewerDir, "sub", "viewer.sock")}},
		},
		{
			name: "escapes viewer dir",
			term: hcctl.Terminal{Name: "crafted-escape", CWD: "/tmp/projA",
				Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: filepath.Join(r.b.ViewerDir, "..", "viewer.sock")}},
		},
		{
			name: "remote terminal with local socket",
			term: hcctl.Terminal{Address: "gpu/t8", Host: "gpu", Name: "remote-viewer", CWD: "/srv/proj",
				Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: filepath.Join(r.b.ViewerDir, "remotesock1.sock")}},
			remote: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := r.fs.AddTerminal(tc.term)
			if err := r.b.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			w := r.b.snapshot()
			blk := w.ByAddr[addr]
			if blk == nil {
				t.Fatalf("no block for %s", addr)
			}
			if blk.Kind.Creator != rex.TerminalCreator || blk.Kind.Flavor != rex.ShellFlavor {
				t.Errorf("kind = %+v, want shell", blk.Kind)
			}
			sid := r.b.IDs.Rex("session", w.SessOf[addr])
			bid := r.b.IDs.Rex("block", addr)
			sock, err := r.b.ViewerSocket(t.Context(), backend.BlockTarget{SessionID: sid, BlockID: bid})
			if !rex.IsErrorCode(err, rex.CodeNotSupported) || sock != "" {
				t.Errorf("ViewerSocket = %q, %v; want not_supported", sock, err)
			}
		})
	}
}

// An existing viewer stops being one when ViewerDir ceases to be this user's
// private folder.
func TestViewerSocketRequiresPrivateDir(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, r.dir+"/a.txt")
	addr, ok := r.b.IDs.Native(v)
	if !ok {
		t.Fatal("viewer block has no hc address")
	}
	if err := os.Chmod(r.b.ViewerDir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.b.ViewerDir, 0o700) })
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if blk := r.b.snapshot().ByAddr[addr]; blk == nil || blk.Kind.Creator != rex.TerminalCreator {
		t.Errorf("block kind = %+v, want shell once ViewerDir is open", blk)
	}
	sock, err := r.b.ViewerSocket(t.Context(), backend.BlockTarget{SessionID: r.sid, BlockID: v})
	if !rex.IsErrorCode(err, rex.CodeNotSupported) || sock != "" {
		t.Errorf("ViewerSocket = %q, %v; want not_supported", sock, err)
	}
}

// Under --remote (Files set) hc terminals are not viewers here, even when
// their labels name a local socket.
func TestViewerSocketRefusedUnderRemote(t *testing.T) {
	r := newViewerRig(t)
	addr := r.fs.AddTerminal(hcctl.Terminal{Name: "remote-crafted", CWD: "/tmp/projA",
		Labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: filepath.Join(r.b.ViewerDir, "abcdef123456.sock")}})
	r.b.Files = backend.LocalFiles{}
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.b.ViewersHere() {
		t.Fatal("ViewersHere() = true under --remote")
	}
	w := r.b.snapshot()
	blk := w.ByAddr[addr]
	if blk == nil || blk.Kind.Creator != rex.TerminalCreator {
		t.Fatalf("block kind = %+v, want shell under --remote", blk)
	}
	sid := r.b.IDs.Rex("session", w.SessOf[addr])
	bid := r.b.IDs.Rex("block", addr)
	if sock, err := r.b.ViewerSocket(t.Context(), backend.BlockTarget{SessionID: sid, BlockID: bid}); !rex.IsErrorCode(err, rex.CodeNotSupported) || sock != "" {
		t.Errorf("ViewerSocket = %q, %v; want not_supported", sock, err)
	}
}

// A backend scoped to a remote hc machine makes no viewers: it declares no
// viewer creator and session.open_items refuses without probing local files.
func TestRemoteScopeHasNoViewers(t *testing.T) {
	fs, b, _ := startTestBackend(t, "gpu")
	fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	fs.AddTerminal(hcctl.Terminal{Address: "gpu/t1", Host: "gpu", Name: "trainer", CWD: "/srv/train"})
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	b.ViewerDir = filepath.Join(vdir, "v")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.ViewersHere() {
		t.Fatal("ViewersHere() = true for a remote-machine backend")
	}
	c, _ := dialTestBackend(t, b)
	var creators api.BlockCreatorListResult
	if err := c.Call(t.Context(), "block_creator.list", nil, &creators); err != nil {
		t.Fatal(err)
	}
	if len(creators.Creators) != 1 || creators.Creators[0].Name != rex.TerminalCreator {
		t.Fatalf("creators = %+v, want only the terminal", creators.Creators)
	}
	var list api.SessionListResult
	if err := c.Call(t.Context(), "session.list", nil, &list); err != nil || len(list.Sessions) != 1 {
		t.Fatalf("session.list = %+v, %v", list, err)
	}
	sid := list.Sessions[0].SessionID
	if err := c.Call(t.Context(), "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	// A missing local path must not be probed first: no viewer opens items.
	err = c.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": sid,
		"items":      []any{map[string]any{"kind": "file", "path": "/does/not/exist.txt"}},
	}, nil)
	want := `not_supported: no block flavor opens items here`
	if err == nil || err.Error() != want {
		t.Errorf("session.open_items = %v, want %s", err, want)
	}
}

// In unified mode a backend serves local and remote hc machines together.
// session.open_items beside an opener on a remote machine is refused before
// it stats the item's path here, where the opener's files are not: a path
// missing on this machine is refused, not not_found, and no viewer starts.
func TestOpenItemsRemoteOpenerRefusedBeforeLocalStat(t *testing.T) {
	r := newViewerRig(t)
	r.fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	remote := r.fs.AddTerminal(hcctl.Terminal{Address: "gpu/t8", Host: "gpu", Name: "trainer", CWD: "/srv/train"})
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := r.b.snapshot()
	rsid := r.b.IDs.Rex("session", w.SessOf[remote])
	rblock := r.b.IDs.Rex("block", remote)
	if err := r.rc.Call(t.Context(), "session.attach", map[string]any{"session_id": rsid}, nil); err != nil {
		t.Fatal(err)
	}
	before := liveTerminalAddrs(t, r.b)
	missing := filepath.Join(t.TempDir(), "missing.txt")
	want := "refused: a viewer runs only on the machine Herdrex runs on, not on gpu"
	for _, tc := range []struct {
		name string
		p    map[string]any
	}{
		{"named remote opener", map[string]any{"session_id": rsid, "opener": rblock}},
		{"focused remote opener", map[string]any{"session_id": rsid}},
	} {
		tc.p["items"] = []any{map[string]any{"kind": "file", "path": missing}}
		err := r.rc.Call(t.Context(), "session.open_items", tc.p, nil)
		if err == nil || err.Error() != want {
			t.Errorf("%s with a missing local path: %v, want %s", tc.name, err, want)
		}
	}
	// An existing local path beside a remote opener is refused too, not
	// opened into a viewer on this machine.
	err := r.rc.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": rsid, "opener": rblock,
		"items": []any{map[string]any{"kind": "file", "path": r.dir + "/a.txt"}},
	}, nil)
	if err == nil || err.Error() != want {
		t.Errorf("remote opener with a local path: %v, want %s", err, want)
	}
	if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
		t.Errorf("terminals after refused open_items = %v, want %v (no viewer spawned)", after, before)
	}
	// A local opener still reports a missing local path as not_found.
	err = r.rc.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": r.sid, "opener": r.shell,
		"items": []any{map[string]any{"kind": "file", "path": missing}},
	}, nil)
	if want := "not_found: cannot open missing.txt: no such file or directory"; err == nil || err.Error() != want {
		t.Errorf("local opener with a missing path: %v, want %s", err, want)
	}
}

// A viewer layout targeting a remote hc machine is refused before any
// terminal is spawned, including a mixed layout whose first leaf is a shell.
func TestRemoteViewerCreationRefusedBeforeSpawn(t *testing.T) {
	r := newViewerRig(t)
	r.fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	remote := r.fs.AddTerminal(hcctl.Terminal{Address: "gpu/t8", Host: "gpu", Name: "trainer", CWD: "/srv/train"})
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := r.b.snapshot()
	rsid := r.b.IDs.Rex("session", w.SessOf[remote])
	rblock := r.b.IDs.Rex("block", remote)
	if err := r.rc.Call(t.Context(), "session.attach", map[string]any{"session_id": rsid}, nil); err != nil {
		t.Fatal(err)
	}
	before := liveTerminalAddrs(t, r.b)
	mixed := map[string]any{"split": map[string]any{
		"direction": "horizontal", "ratio": 0.5,
		"before": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
		"after":  map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor}},
	}}
	err := r.rc.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": rsid, "anchor_id": rblock, "direction": "horizontal", "side": "after",
		"layout": mixed, "focus": true,
	}, nil)
	want := "refused: a viewer runs only on the machine Herdrex runs on, not on gpu"
	if err == nil || err.Error() != want {
		t.Fatalf("new_split viewer on remote: %v, want %s", err, want)
	}
	if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
		t.Fatalf("terminals after refused split = %v, want %v (no terminal spawned)", after, before)
	}
	var blocks api.SessionListBlocksResult
	if err := r.rc.Call(t.Context(), "session.list_blocks", map[string]any{"session_id": rsid}, &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks.Blocks) != 1 || api.Val(blocks.Blocks[0].BlockID) != rblock {
		t.Fatalf("remote session blocks = %+v, want only the opener", blocks.Blocks)
	}
}

// A mixed layout that spawns a shell before a later viewer leaf is refused
// leaves nothing behind: session.new_split, session.new_window and
// session.create all roll back the terminals, layout and bridge state.
func TestMixedLayoutRollbackOnViewerRefusal(t *testing.T) {
	mixed := map[string]any{"split": map[string]any{
		"direction": "horizontal", "ratio": 0.5,
		"before": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
		"after":  map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor}},
	}}
	openDir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(openDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openDir, 0o777); err != nil {
		t.Fatal(err)
	}
	setup := func(t *testing.T) *viewerRig {
		t.Helper()
		r := newViewerRig(t)
		r.b.ViewerDir = openDir
		return r
	}

	t.Run("new_split", func(t *testing.T) {
		r := setup(t)
		before := liveTerminalAddrs(t, r.b)
		stateBefore := bridgeStateJSON(t, r.b)
		err := r.rc.Call(t.Context(), "session.new_split", map[string]any{
			"session_id": r.sid, "anchor_id": r.shell, "direction": "horizontal", "side": "after",
			"layout": mixed, "focus": true,
		}, nil)
		if !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), openDir) {
			t.Fatalf("new_split = %v, want internal naming %s", err, openDir)
		}
		if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
			t.Errorf("terminals after failed split = %v, want %v", after, before)
		}
		if stateAfter := bridgeStateJSON(t, r.b); stateAfter != stateBefore {
			t.Errorf("bridge state changed after failed split:\nbefore %s\nafter  %s", stateBefore, stateAfter)
		}
		var blocks api.SessionListBlocksResult
		if err := r.rc.Call(t.Context(), "session.list_blocks", map[string]any{"session_id": r.sid}, &blocks); err != nil {
			t.Fatal(err)
		}
		if len(blocks.Blocks) != 1 || api.Val(blocks.Blocks[0].BlockID) != r.shell {
			t.Errorf("session blocks = %+v, want only the shell", blocks.Blocks)
		}
	})

	t.Run("new_window", func(t *testing.T) {
		r := setup(t)
		before := liveTerminalAddrs(t, r.b)
		stateBefore := bridgeStateJSON(t, r.b)
		var viewBefore rex.View
		if err := r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &viewBefore); err != nil {
			t.Fatal(err)
		}
		err := r.rc.Call(t.Context(), "session.new_window", map[string]any{
			"session_id": r.sid, "layout": mixed, "focus": true,
		}, nil)
		if !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), openDir) {
			t.Fatalf("new_window = %v, want internal naming %s", err, openDir)
		}
		if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
			t.Errorf("terminals after failed window = %v, want %v", after, before)
		}
		if stateAfter := bridgeStateJSON(t, r.b); stateAfter != stateBefore {
			t.Errorf("bridge state changed after failed window:\nbefore %s\nafter  %s", stateBefore, stateAfter)
		}
		var viewAfter rex.View
		if err := r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &viewAfter); err != nil {
			t.Fatal(err)
		}
		if len(viewAfter.Windows) != len(viewBefore.Windows) {
			t.Errorf("windows = %d, want %d", len(viewAfter.Windows), len(viewBefore.Windows))
		}
	})

	t.Run("create", func(t *testing.T) {
		r := setup(t)
		before := liveTerminalAddrs(t, r.b)
		stateBefore := bridgeStateJSON(t, r.b)
		err := r.rc.Call(t.Context(), "session.create", map[string]any{
			"label": "dev",
			"initial_windows": []any{map[string]any{
				"layout": mixed,
			}},
		}, nil)
		if !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), openDir) {
			t.Fatalf("session.create = %v, want internal naming %s", err, openDir)
		}
		if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
			t.Errorf("terminals after failed create = %v, want %v", after, before)
		}
		if stateAfter := bridgeStateJSON(t, r.b); stateAfter != stateBefore {
			t.Errorf("bridge state changed after failed create:\nbefore %s\nafter  %s", stateBefore, stateAfter)
		}
	})

	t.Run("create_second_window", func(t *testing.T) {
		r := setup(t)
		before := liveTerminalAddrs(t, r.b)
		err := r.rc.Call(t.Context(), "session.create", map[string]any{
			"label": "dev2",
			"initial_windows": []any{
				map[string]any{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}}},
				map[string]any{"layout": mixed},
			},
		}, nil)
		if !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), openDir) {
			t.Fatalf("session.create = %v, want internal naming %s", err, openDir)
		}
		if after := liveTerminalAddrs(t, r.b); !slices.Equal(after, before) {
			t.Errorf("terminals after failed create = %v, want %v", after, before)
		}
	})
}

// Polled status changes of a viewer block never become process, status or
// notification events, as a viewer has no process of its own.
func TestViewerBlockStatusChangesNotEmitted(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shellAddr, _ := r.b.IDs.Native(r.shell)
	viewerAddr, ok := r.b.IDs.Native(v)
	if !ok {
		t.Fatal("viewer block has no hc address")
	}
	// A marker event after the viewer's creation events flushes them from
	// the client's queue, so only later events are examined.
	r.fs.UpdateTerminal(shellAddr, func(x *hcctl.Terminal) { x.Title = "marker" })
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	readUntil := func(match func(rex.BlockEvent) bool, watchViewer bool) (bad []string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-r.rc.Events():
				if ev.Type != "session_event" {
					continue
				}
				var se rex.SessionEvent
				if json.Unmarshal(ev.Payload, &se) != nil || se.Event.Type != "block_event" {
					continue
				}
				var be rex.BlockEvent
				if json.Unmarshal(se.Event.Payload, &be) != nil {
					continue
				}
				if watchViewer && be.BlockID == v && (be.Name == "process_changed" || be.Name == "program_status_changed" || be.Name == "desktop_notification") {
					bad = append(bad, be.Name)
				}
				if match(be) {
					return bad
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event; viewer events so far: %v", bad)
			}
		}
	}
	readUntil(func(be rex.BlockEvent) bool { return be.BlockID == r.shell && be.Name == "title_changed" }, false)
	r.fs.UpdateTerminal(viewerAddr, func(x *hcctl.Terminal) {
		x.Foreground = &hcctl.Foreground{PID: 424242, Name: "phantom", Argv: []string{"phantom"}}
		x.Status = hcctl.Status{State: "blocked", App: "claude-code", Kind: "permission", Msg: "Allow?"}
	})
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.fs.UpdateTerminal(shellAddr, func(x *hcctl.Terminal) {
		x.Status = hcctl.Status{State: "done", App: "claude-code"}
	})
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	bad := readUntil(func(be rex.BlockEvent) bool { return be.BlockID == r.shell && be.Name == "program_status_changed" }, true)
	if len(bad) > 0 {
		t.Errorf("viewer block emitted %v, want no process, status or notification events", bad)
	}
}

// session.open_items focuses the created viewer even when the opener lives in
// a window that was not the session's active one.
func TestOpenItemsActivatesOpenerWindow(t *testing.T) {
	r := newViewerRig(t)
	// A second window of the same session, listed after the first.
	openerAddr := r.fs.AddTerminal(hcctl.Terminal{Name: "second", CWD: "/tmp/projA",
		Labels: map[string]string{"rex.window": "win2"}})
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var before rex.View
	if err := r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &before); err != nil {
		t.Fatal(err)
	}
	if len(before.Windows) != 2 {
		t.Fatalf("windows = %d, want 2", len(before.Windows))
	}
	opener := r.b.IDs.Rex("block", openerAddr)
	if api.Val(before.ActiveWindowID) == before.Windows[1].WindowID {
		t.Fatal("test setup: the opener's window must start inactive")
	}
	var res api.SessionOpenItemsResult
	if err := r.rc.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": r.sid, "opener": opener,
		"items": []any{map[string]any{"kind": "file", "path": r.dir + "/a.txt"}},
	}, &res); err != nil {
		t.Fatal(err)
	}
	v := api.Val(res.BlockID)
	var after rex.View
	if err := r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &after); err != nil {
		t.Fatal(err)
	}
	viewerWindow := ""
	for _, w := range after.Windows {
		for _, l := range w.Layers {
			for _, blk := range l.Blocks {
				if blk.BlockID == v {
					viewerWindow = w.WindowID
					if api.Val(w.FocusedBlockID) != v {
						t.Errorf("focused block = %v, want viewer %s", api.Val(w.FocusedBlockID), v)
					}
				}
			}
		}
	}
	if viewerWindow == "" {
		t.Fatalf("viewer %s not in session.view", v)
	}
	if got := api.Val(after.ActiveWindowID); got != viewerWindow {
		t.Errorf("active_window_id = %s, want the viewer's window %s", got, viewerWindow)
	}
}

func TestBlockCreatorListNilClient(t *testing.T) {
	r := newViewerRig(t)
	defer func() {
		if rec := recover(); rec != nil {
			t.Fatalf("BlockCreatorList(nil) panicked: %v", rec)
		}
	}()
	res, err := r.b.BlockCreatorList(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range res.Creators {
		names = append(names, c.Name)
	}
	if !slices.Contains(names, rex.TerminalCreator) || !slices.Contains(names, rex.ViewerCreator) {
		t.Fatalf("creators = %v, want terminal and viewer", names)
	}
}
