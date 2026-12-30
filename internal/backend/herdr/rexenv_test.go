package herdr

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

func TestInjectRexEnvLocal(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	b.Listeners = []backend.Listener{
		{Endpoint: "100.64.1.2:7388", Transport: "tcp", Primary: backend.Ptr(true)},
		{Endpoint: "127.0.0.1:7388", Transport: "tcp"},
	}
	c, _ := rexTestClient(t, b)
	const wantServer = "http://127.0.0.1:7388"

	checkEnv := func(name string, params map[string]any, wantSess, wantBlock string) {
		t.Helper()
		env, _ := params["env"].(map[string]any)
		if env["TERM_PROGRAM"] != "rex" || env["TERM_PROGRAM_VERSION"] != Version ||
			env["REX_SERVER"] != wantServer || env["REX_SESSION"] != wantSess || env["REX_BLOCK"] != wantBlock {
			t.Fatalf("%s env = %+v, want TERM_PROGRAM=rex TERM_PROGRAM_VERSION=%s REX_SERVER=%s REX_SESSION=%s REX_BLOCK=%s",
				name, env, Version, wantServer, wantSess, wantBlock)
		}
	}

	// 1. session.create with nested split + second window.
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	call(t, c, "session.create", map[string]any{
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
	}, &created)

	// 2. session.new_window, session.new_split, session.new_layer.
	var nw struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	call(t, c, "session.new_window", map[string]any{
		"session_id": created.SessionID,
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &nw)

	var sp struct {
		BlockIDs []string `json:"block_ids"`
	}
	call(t, c, "session.new_split", map[string]any{
		"session_id": created.SessionID,
		"anchor_id":  nw.BlockIDs[0],
		"direction":  "vertical",
		"side":       "after",
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &sp)

	var lay struct {
		BlockIDs []string `json:"block_ids"`
	}
	call(t, c, "session.new_layer", map[string]any{
		"session_id": created.SessionID,
		"window_id":  nw.WindowID,
		"bounds":     []float64{0.1, 0.1, 0.6, 0.6},
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &lay)

	f.edit(func(s *fakeState) {
		if len(s.wsCreates) != 1 || len(s.tabCreates) != 2 || len(s.splits) != 3 {
			t.Fatalf("counts ws=%d tab=%d split=%d", len(s.wsCreates), len(s.tabCreates), len(s.splits))
		}
		checkEnv("workspace.create", s.wsCreates[0], created.SessionID, created.InitialWindows[0].BlockIDs[0])
		if env, _ := s.wsCreates[0]["env"].(map[string]any); env["FOO"] != "bar" {
			t.Fatalf("workspace.create lost FOO=bar: %+v", env)
		}
		checkEnv("split(create)", s.splits[0], created.SessionID, created.InitialWindows[0].BlockIDs[1])
		checkEnv("tab.create(w2)", s.tabCreates[0], created.SessionID, created.InitialWindows[1].BlockIDs[0])
		checkEnv("tab.create(new_window)", s.tabCreates[1], created.SessionID, nw.BlockIDs[0])
		checkEnv("pane.split(new_split)", s.splits[1], created.SessionID, sp.BlockIDs[0])
		checkEnv("pane.split(new_layer)", s.splits[2], created.SessionID, lay.BlockIDs[0])
	})

	// 3. session.view reports the exact same bound session and block IDs.
	var view rex.View
	call(t, c, "session.view", map[string]any{"session_id": created.SessionID}, &view)
	gotBlocks := map[string]bool{}
	for _, w := range view.Windows {
		for _, l := range w.Layers {
			for _, blk := range l.Blocks {
				gotBlocks[blk.BlockID] = true
			}
		}
	}
	for _, want := range []string{
		created.InitialWindows[0].BlockIDs[0],
		created.InitialWindows[0].BlockIDs[1],
		created.InitialWindows[1].BlockIDs[0],
		nw.BlockIDs[0],
		sp.BlockIDs[0],
		lay.BlockIDs[0],
	} {
		if !gotBlocks[want] {
			t.Fatalf("session.view missing block %s (got %+v)", want, gotBlocks)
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
				{Endpoint: "100.64.1.2:17388", Transport: "tcp", Primary: backend.Ptr(true)},
				{Endpoint: "127.0.0.1:17388", Transport: "tcp"},
			},
			wantServer: "http://100.64.1.2:17388",
		},
		{
			name: "loopback_only",
			listeners: []backend.Listener{
				{Endpoint: "127.0.0.1:17388", Transport: "tcp", Primary: backend.Ptr(true)},
			},
			wantServer: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHerdr(t)
			b := registered(f.api)
			b.Files = backend.LocalFiles{} // simulates --remote bridge
			b.Listeners = tc.listeners
			c, _ := rexTestClient(t, b)

			var created struct {
				SessionID      string `json:"session_id"`
				InitialWindows []struct {
					BlockIDs []string `json:"block_ids"`
				} `json:"initial_windows"`
			}
			call(t, c, "session.create", map[string]any{"label": "remote"}, &created)
			bid := created.InitialWindows[0].BlockIDs[0]
			f.edit(func(s *fakeState) {
				if len(s.wsCreates) != 1 {
					t.Fatalf("wsCreates = %d, want 1", len(s.wsCreates))
				}
				env, _ := s.wsCreates[0]["env"].(map[string]any)
				gotServer, _ := env["REX_SERVER"].(string)
				if env["TERM_PROGRAM"] != "rex" || env["TERM_PROGRAM_VERSION"] != Version ||
					gotServer != tc.wantServer || env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != bid {
					t.Fatalf("--remote herdr env = %+v, want REX_SERVER=%q REX_SESSION=%s REX_BLOCK=%s", env, tc.wantServer, created.SessionID, bid)
				}
			})
		})
	}
}
