package tmux

import (
	"net/http/httptest"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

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
		if env["TERM_PROGRAM"] != "rex" || env["TERM_PROGRAM_VERSION"] != Version ||
			env["REX_SERVER"] != wantServer || env["REX_SESSION"] != wantSession || env["REX_BLOCK"] != blockID {
			t.Fatalf("pane %s env = %+v, want TERM_PROGRAM=rex TERM_PROGRAM_VERSION=%s REX_SERVER=%s REX_SESSION=%s REX_BLOCK=%s",
				addr, env, Version, wantServer, wantSession, blockID)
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
			if env["TERM_PROGRAM"] != "rex" || env["TERM_PROGRAM_VERSION"] != Version ||
				env["REX_SERVER"] != tc.wantServer || env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != bid {
				t.Fatalf("--remote tmux env = %+v, want REX_SERVER=%q REX_SESSION=%s REX_BLOCK=%s", env, tc.wantServer, created.SessionID, bid)
			}
		})
	}
}
