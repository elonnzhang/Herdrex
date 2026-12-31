package tmux

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func checkNoRexSessionEnv(t *testing.T, b *Backend, fake *tmuxctl.FakeServer, sessionID string) {
	t.Helper()
	native, ok := b.IDs.Native(sessionID)
	if !ok {
		t.Fatalf("unknown Rex session %q", sessionID)
	}
	env := fake.SessionEnv(native)
	if env == nil {
		t.Fatalf("tmux session %q for %q not found", native, sessionID)
	}
	for _, key := range []string{"REX_SERVER", "REX_SESSION", "REX_BLOCK"} {
		if value, present := env[key]; present {
			t.Errorf("tmux session %s still has %s=%q", native, key, value)
		}
	}
}

func TestInjectRexEnvLocalAndPersist(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	b := New(fake, "rexenv-test")
	t.Cleanup(b.Close)
	b.Listeners = []backend.Listener{
		{Endpoint: "100.64.1.2:7390", Transport: "tcp", Primary: backend.Ptr(true)},
		{Endpoint: "127.0.0.1:7390", Transport: "tcp"},
	}
	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	rc, err := client.Dial(ctx, ts.URL, &client.Options{Kind: "cli", Name: "rexenv-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	const wantServer = "http://127.0.0.1:7390"
	checkPaneEnv := func(blockID, wantSession string) {
		t.Helper()
		addr, ok := b.IDs.Native(blockID)
		if !ok {
			t.Fatalf("unknown block id %q", blockID)
		}
		_, _, _, env, ok := fake.Spawned(addr)
		if !ok {
			t.Fatalf("pane %s not found in fake tmux", addr)
		}
		if env["REX_SERVER"] != wantServer || env["REX_SESSION"] != wantSession || env["REX_BLOCK"] != blockID {
			t.Fatalf("pane %s env = %+v, want REX_SERVER=%s REX_SESSION=%s REX_BLOCK=%s",
				addr, env, wantServer, wantSession, blockID)
		}
		if v, ok := env["TERM_PROGRAM"]; ok {
			t.Fatalf("pane %s env set TERM_PROGRAM=%v, want tmux's own", addr, v)
		}
		if v, ok := env["TERM_PROGRAM_VERSION"]; ok {
			t.Fatalf("pane %s env set TERM_PROGRAM_VERSION=%v, want tmux's own", addr, v)
		}
	}

	// 1. session.create with nested split + second window.
	var created backend.SessionCreateResult
	if err := rc.Call(ctx, "session.create", map[string]any{
		"label": "work",
		"initial_windows": []any{
			map[string]any{
				"window_label": "w1",
				"layout": map[string]any{
					"split": map[string]any{
						"direction": "horizontal",
						"ratio":     0.5,
						"before":    map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"env": map[string]any{"FOO": "bar"}}}},
						"after":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
					},
				},
			},
			map[string]any{
				"window_label": "w2",
				"layout":       map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
			},
		},
	}, &created); err != nil {
		t.Fatal(err)
	}
	allBlocks := []string{
		created.InitialWindows[0].BlockIDs[0],
		created.InitialWindows[0].BlockIDs[1],
		created.InitialWindows[1].BlockIDs[0],
	}
	for _, bid := range allBlocks {
		checkPaneEnv(bid, created.SessionID)
	}
	firstPane, _ := b.IDs.Native(allBlocks[0])
	_, _, _, firstEnv, _ := fake.Spawned(firstPane)
	if firstEnv["FOO"] != "bar" {
		t.Fatalf("FOO env = %q, want bar", firstEnv["FOO"])
	}
	// The session environment must not keep the first pane's Rex ids: every
	// later window, split and viewer in the session inherits it.
	checkNoRexSessionEnv(t, b, fake, created.SessionID)

	// 2. session.new_window, session.new_split, session.new_layer.
	var nw backend.SessionNewWindowResult
	if err := rc.Call(ctx, "session.new_window", map[string]any{
		"session_id": created.SessionID,
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &nw); err != nil {
		t.Fatal(err)
	}
	checkPaneEnv(nw.BlockIDs[0], created.SessionID)

	var sp backend.SessionNewSplitResult
	if err := rc.Call(ctx, "session.new_split", map[string]any{
		"session_id": created.SessionID,
		"anchor_id":  nw.BlockIDs[0],
		"direction":  "vertical",
		"side":       "after",
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &sp); err != nil {
		t.Fatal(err)
	}
	checkPaneEnv(sp.BlockIDs[0], created.SessionID)

	var lay backend.SessionNewLayerResult
	if err := rc.Call(ctx, "session.new_layer", map[string]any{
		"session_id": created.SessionID,
		"window_id":  *nw.WindowID,
		"bounds":     []float64{0.1, 0.1, 0.6, 0.6},
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &lay); err != nil {
		t.Fatal(err)
	}
	checkPaneEnv(lay.BlockIDs[0], created.SessionID)

	// 3. Restart recovery: a new Backend reading the same tmux server restores
	// the exact same session_id and block_ids from @rex_session_id / @rex_block_id.
	b2 := New(fake, "rexenv-test")
	t.Cleanup(b2.Close)
	if err := backend.Register(server.New(), b2); err != nil {
		t.Fatal(err)
	}
	if err := b2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := b2.IDs.Native(created.SessionID); !ok {
		t.Fatalf("restarted tmux backend lost session id %s", created.SessionID)
	}
	for _, bid := range append(allBlocks, nw.BlockIDs[0], sp.BlockIDs[0], lay.BlockIDs[0]) {
		if _, ok := b2.IDs.Native(bid); !ok {
			t.Fatalf("restarted tmux backend lost block id %s", bid)
		}
	}
}

func TestInjectRexEnvRemoteBridge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		listeners  []backend.Listener
		wantServer string
	}{
		{
			name: "tailscale_reachable",
			listeners: []backend.Listener{
				{Endpoint: "100.64.1.2:17390", Transport: "tcp", Primary: backend.Ptr(true)},
				{Endpoint: "127.0.0.1:17390", Transport: "tcp"},
			},
			wantServer: "http://100.64.1.2:17390",
		},
		{
			name: "loopback_only",
			listeners: []backend.Listener{
				{Endpoint: "127.0.0.1:17390", Transport: "tcp", Primary: backend.Ptr(true)},
			},
			wantServer: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := tmuxctl.NewFakeServer()
			b := New(fake, "remote-test-"+tc.name)
			t.Cleanup(b.Close)
			b.Files = backend.LocalFiles{} // simulates --remote bridge
			b.Listeners = tc.listeners

			srv := server.New()
			if err := backend.Register(srv, b); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			ctx := t.Context()
			if err := b.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			rc, err := client.Dial(ctx, ts.URL, &client.Options{Kind: "cli", Name: "remote-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()

			var created backend.SessionCreateResult
			if err := rc.Call(ctx, "session.create", map[string]any{"label": "remote"}, &created); err != nil {
				t.Fatal(err)
			}
			bid := created.InitialWindows[0].BlockIDs[0]
			addr, _ := b.IDs.Native(bid)
			_, _, _, env, _ := fake.Spawned(addr)
			if env["REX_SERVER"] != tc.wantServer || env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != bid {
				t.Fatalf("--remote tmux env = %+v, want REX_SERVER=%q REX_SESSION=%s REX_BLOCK=%s", env, tc.wantServer, created.SessionID, bid)
			}
			if v, ok := env["TERM_PROGRAM"]; ok {
				t.Fatalf("--remote tmux env set TERM_PROGRAM=%v, want tmux's own", v)
			}
		})
	}
}

func TestInjectRexEnvSkipsViewer(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	f := newFixture(t, fake, "rexenv-viewer")
	f.b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	f.b.ViewerDir = viewerTestDir(t)
	f.b.Listeners = []backend.Listener{{Endpoint: "127.0.0.1:7390", Transport: "tcp", Primary: backend.Ptr(true)}}

	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	layout := map[string]any{"split": map[string]any{
		"direction": "horizontal", "ratio": 0.5,
		"before": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
		"after":  map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor, "options": map[string]any{"path": path}}},
	}}
	var created backend.SessionCreateResult
	if err := f.call(t, "session.create", map[string]any{
		"label":           "viewer",
		"initial_windows": []any{map[string]any{"layout": layout}},
	}, &created); err != nil {
		t.Fatal(err)
	}
	shellID, viewerID := created.InitialWindows[0].BlockIDs[0], created.InitialWindows[0].BlockIDs[1]
	shellAddr, ok := f.b.IDs.Native(shellID)
	if !ok {
		t.Fatalf("unknown shell block id %q", shellID)
	}
	viewerAddr, ok := f.b.IDs.Native(viewerID)
	if !ok {
		t.Fatalf("unknown viewer block id %q", viewerID)
	}
	if _, bound := f.b.IDs.Bound("block", shellAddr); !bound {
		t.Fatal("shell block has no bound Rex id")
	}
	if _, bound := f.b.IDs.Bound("block", viewerAddr); bound {
		t.Fatal("viewer block got a bound Rex id")
	}
	_, _, _, env, _ := fake.Spawned(shellAddr)
	if env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != shellID {
		t.Fatalf("shell env = %+v, want REX_SESSION=%s REX_BLOCK=%s", env, created.SessionID, shellID)
	}
	_, vargv, _, venv, _ := fake.Spawned(viewerAddr)
	if _, ok := venv["REX_SESSION"]; ok || venv["REX_SERVER"] != "" || venv["REX_BLOCK"] != "" {
		t.Fatalf("viewer env = %+v, want no Rex env", venv)
	}
	if _, ok := venv["TERM_PROGRAM"]; ok {
		t.Fatalf("viewer env = %+v, want no TERM_PROGRAM injection", venv)
	}
	// The viewer command itself drops Rex variables a session or server
	// environment may carry.
	wantHead := []string{"/usr/bin/env", "-u", "REX_SERVER", "-u", "REX_SESSION", "-u", "REX_BLOCK"}
	if len(vargv) < len(wantHead)+1 || !slices.Equal(vargv[:len(wantHead)], wantHead) || vargv[len(wantHead)] != f.b.ViewerProgram[0] {
		t.Fatalf("viewer argv = %q, want prefix %q then %q", vargv, wantHead, f.b.ViewerProgram[0])
	}
	checkNoRexSessionEnv(t, f.b, fake, created.SessionID)
	snap, err := fake.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Panes {
		if p.ID == viewerAddr && p.RexBlockID != "" {
			t.Fatalf("viewer pane @rex_block_id = %q, want empty", p.RexBlockID)
		}
		if p.ID == shellAddr && p.RexBlockID != shellID {
			t.Fatalf("shell pane @rex_block_id = %q, want %q", p.RexBlockID, shellID)
		}
	}
	if got := created.InitialWindows[0].BlockIDs[1]; got == "" {
		t.Fatal("viewer block has no Rex id")
	}
}

// A session or pane bound at creation that vanishes before the first snapshot
// holding it does not stay bound.
func TestPendingBindingsClearedWhenMissing(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	b := New(fake, "pending-test")
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid, bid := b.IDs.NewRex("session"), b.IDs.NewRex("block")
	if !b.IDs.Bind("session", "$99", sid) || !b.IDs.Bind("block", "%99", bid) {
		t.Fatal("bind failed")
	}
	b.noteBinding("session", "$99", sid)
	b.noteBinding("block", "%99", bid)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.IDs.Bound("session", "$99"); ok {
		t.Fatal("session binding survived missing from a snapshot requested after it")
	}
	if _, ok := b.IDs.Bound("block", "%99"); ok {
		t.Fatal("block binding survived missing from a snapshot requested after it")
	}
}
