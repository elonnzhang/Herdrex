package herdr

import (
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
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
		if env["REX_SERVER"] != wantServer || env["REX_SESSION"] != wantSess || env["REX_BLOCK"] != wantBlock {
			t.Fatalf("%s env = %+v, want REX_SERVER=%s REX_SESSION=%s REX_BLOCK=%s",
				name, env, wantServer, wantSess, wantBlock)
		}
		if v, ok := env["TERM_PROGRAM"]; ok {
			t.Fatalf("%s env set TERM_PROGRAM=%v, want Herdr's own", name, v)
		}
		if v, ok := env["TERM_PROGRAM_VERSION"]; ok {
			t.Fatalf("%s env set TERM_PROGRAM_VERSION=%v, want Herdr's own", name, v)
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
				if gotServer != tc.wantServer || env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != bid {
					t.Fatalf("--remote herdr env = %+v, want REX_SERVER=%q REX_SESSION=%s REX_BLOCK=%s", env, tc.wantServer, created.SessionID, bid)
				}
				if v, ok := env["TERM_PROGRAM"]; ok {
					t.Fatalf("--remote herdr env set TERM_PROGRAM=%v, want Herdr's own", v)
				}
			})
		})
	}
}

func TestInjectRexEnvPersist(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	b.Listeners = []backend.Listener{
		{Endpoint: "100.64.1.2:17388", Transport: "tcp", Primary: backend.Ptr(true)},
		{Endpoint: "127.0.0.1:17388", Transport: "tcp"},
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)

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
						"before":    map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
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

	blocks := []string{
		created.InitialWindows[0].BlockIDs[0],
		created.InitialWindows[0].BlockIDs[1],
		created.InitialWindows[1].BlockIDs[0],
		nw.BlockIDs[0],
		sp.BlockIDs[0],
		lay.BlockIDs[0],
	}

	// The session id lives on the workspace; block ids on their panes.
	f.edit(func(s *fakeState) {
		if len(s.snap.Workspaces) != 1 {
			t.Fatalf("workspaces = %d, want 1", len(s.snap.Workspaces))
		}
		ws := s.snap.Workspaces[0]
		if ws.Tokens[tokenSession] != created.SessionID {
			t.Fatalf("workspace tokens = %v, want rex_session=%s", ws.Tokens, created.SessionID)
		}
		if len(s.wsMetadata) != 1 {
			t.Fatalf("workspace.report_metadata calls = %d, want 1", len(s.wsMetadata))
		}
		for _, bid := range blocks {
			native, ok := b.IDs.Native(bid)
			if !ok {
				t.Fatalf("block %s has no native pane", bid)
			}
			var pane *jsonapi.Pane
			for i := range s.snap.Panes {
				if s.snap.Panes[i].ID == native {
					pane = &s.snap.Panes[i]
				}
			}
			if pane == nil || pane.Tokens[tokenBlock] != bid {
				t.Fatalf("pane %s tokens = %v, want rex_block=%s", native, pane, bid)
			}
		}
	})

	// Restart: a fresh bridge connected to the same Herdr restores the same
	// session id from the workspace token and block ids from pane tokens.
	b2 := registered(f.api)
	b2.Listeners = b.Listeners
	if err := b2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	wsNative, ok := b2.IDs.Native(created.SessionID)
	if !ok || b2.IDs.Rex("session", wsNative) != created.SessionID {
		t.Fatalf("restarted herdr backend lost session id %s (native=%q ok=%v)", created.SessionID, wsNative, ok)
	}
	f.edit(func(s *fakeState) {
		if wsNative != s.snap.Workspaces[0].ID {
			t.Fatalf("session id %s resolved to %q, want workspace %q", created.SessionID, wsNative, s.snap.Workspaces[0].ID)
		}
	})
	for _, bid := range blocks {
		native, ok := b2.IDs.Native(bid)
		if !ok || b2.IDs.Rex("block", native) != bid {
			t.Fatalf("restarted herdr backend lost block id %s (native=%q ok=%v)", bid, native, ok)
		}
	}
	var view rex.View
	c2, _ := rexTestClient(t, b2)
	call(t, c2, "session.view", map[string]any{"session_id": created.SessionID}, &view)
	gotView := map[string]bool{}
	for _, w := range view.Windows {
		for _, l := range w.Layers {
			for _, blk := range l.Blocks {
				gotView[blk.BlockID] = true
			}
		}
	}
	for _, bid := range blocks {
		if !gotView[bid] {
			t.Fatalf("restarted session.view missing block %s (got %v)", bid, gotView)
		}
	}
}

// The session id lives on the workspace, so it survives when no pane that
// carries a token is left, and block ids of panes without tokens fall back to
// deterministic ids.
func TestInjectRexEnvPersistAfterTokenPanesGone(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	b.Listeners = []backend.Listener{{Endpoint: "127.0.0.1:17388", Transport: "tcp", Primary: backend.Ptr(true)}}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	call(t, c, "session.create", map[string]any{"label": "work"}, &created)
	bid := created.InitialWindows[0].BlockIDs[0]
	wsNative, _ := b.IDs.Native(created.SessionID)

	// The last token-carrying pane exits; only a native pane remains in the
	// workspace.
	f.edit(func(s *fakeState) {
		s.snap.Panes = []jsonapi.Pane{{ID: "native-p1", TabID: "native-t", WorkspaceID: wsNative}}
		s.snap.Tabs = []jsonapi.Tab{{ID: "native-t", WorkspaceID: wsNative}}
		s.snap.Layouts = []jsonapi.TabLayout{{
			TabID: "native-t", WorkspaceID: wsNative, FocusedPaneID: "native-p1",
			Panes: []jsonapi.LayoutPane{{PaneID: "native-p1", Rect: jsonapi.Rect{Width: 80, Height: 24}}},
		}}
		s.layouts = map[string]*jsonapi.LayoutNode{"native-t": {Type: "pane", PaneID: "native-p1"}}
		for i := range s.snap.Workspaces {
			if s.snap.Workspaces[i].ID == wsNative {
				s.snap.Workspaces[i].ActiveTabID = "native-t"
			}
		}
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.IDs.Native(bid); ok {
		t.Fatalf("closed pane's block id %s still resolves", bid)
	}

	b2 := registered(f.api)
	b2.Listeners = b.Listeners
	if err := b2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := b2.IDs.Native(created.SessionID); !ok || got != wsNative {
		t.Fatalf("restarted backend session id %s -> (%q, %v), want workspace %q", created.SessionID, got, ok, wsNative)
	}
	if got := b2.IDs.Rex("session", wsNative); got != created.SessionID {
		t.Fatalf("Rex(session, %s) = %q, want %q", wsNative, got, created.SessionID)
	}
}

// Metadata tokens cannot steal an id from another workspace or pane, and a
// pane-level rex_session token is ignored now that sessions live on
// workspaces.
func TestRexIDTokensCannotHijack(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	// Two workspaces and panes, no tokens yet.
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "p1")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "p2")
	})
	// Deterministic ids a restarted bridge computes for the same host.
	scratch := backend.NewIDs(f.api)
	detS2 := scratch.Rex("session", "w2")
	detB1 := scratch.Rex("block", "p1")
	sid1 := scratch.NewRex("session")
	bid2 := scratch.NewRex("block")
	f.edit(func(s *fakeState) {
		s.snap.Workspaces[0].Tokens = map[string]string{tokenSession: sid1}
		// w2 claims w1's id and p1's deterministic id; it must keep derived ids.
		s.snap.Workspaces[1].Tokens = map[string]string{tokenSession: sid1}
		s.snap.Panes[0].Tokens = map[string]string{tokenBlock: detB1}
		// p2 carries a token equal to p1's deterministic block id, and a
		// pane-level session token pointing at w1's session.
		s.snap.Panes[1].Tokens = map[string]string{tokenBlock: detB1, tokenSession: sid1}
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := b.IDs.Native(sid1); !ok || got != "w1" {
		t.Fatalf("Native(%s) = (%q, %v), want (w1, true)", sid1, got, ok)
	}
	if got := b.IDs.Rex("session", "w1"); got != sid1 {
		t.Fatalf("Rex(session, w1) = %q, want %q", got, sid1)
	}
	// w2 cannot take sid1 or w2's deterministic id cannot be taken either.
	if got, ok := b.IDs.Native(detS2); ok && got != "w2" {
		t.Fatalf("Native(%s) = %q, want w2 or unbound", detS2, got)
	}
	if got := b.IDs.Rex("session", "w2"); got != detS2 || got == sid1 {
		t.Fatalf("Rex(session, w2) = %q, want derived %q", got, detS2)
	}
	// p1 keeps its deterministic block id: p2's token cannot steal it.
	if got := b.IDs.Rex("block", "p1"); got != detB1 {
		t.Fatalf("Rex(block, p1) = %q, want %q", got, detB1)
	}
	if got, ok := b.IDs.Native(detB1); !ok || got != "p1" {
		t.Fatalf("Native(%s) = (%q, %v), want (p1, true)", detB1, got, ok)
	}
	if got := b.IDs.Rex("block", "p2"); got == detB1 {
		t.Fatalf("Rex(block, p2) = %q, collides with p1", got)
	}
	if _, ok := b.IDs.Native(bid2); ok {
		t.Fatalf("Native(%s) resolved an unbound id", bid2)
	}
	// The pane-level rex_session token did not bind w2 to sid1.
	if got, ok := b.IDs.Native(sid1); !ok || got != "w1" {
		t.Fatalf("Native(%s) after bind = (%q, %v), want (w1, true)", sid1, got, ok)
	}
}

// A report that fails transiently is retried, and one that keeps failing
// does not fail the create.
func TestReportSessionIDRetries(t *testing.T) {
	old := reportRetryDelays
	reportRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { reportRetryDelays = old })

	f := newFakeHerdr(t)
	b := registered(f.api)
	b.Listeners = []backend.Listener{{Endpoint: "127.0.0.1:17388", Transport: "tcp", Primary: backend.Ptr(true)}}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	fails, attempts := 2, 0
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "workspace.report_metadata" {
				attempts++
				if fails > 0 {
					fails--
					return "busy"
				}
			}
			return ""
		}
	})
	c, _ := rexTestClient(t, b)
	var created struct {
		SessionID string `json:"session_id"`
	}
	call(t, c, "session.create", map[string]any{"label": "retry"}, &created)
	f.edit(func(s *fakeState) {
		if attempts != 3 {
			t.Fatalf("workspace.report_metadata attempts = %d, want 3", attempts)
		}
		if got := s.snap.Workspaces[0].Tokens[tokenSession]; got != created.SessionID {
			t.Fatalf("workspace rex_session = %q, want %q", got, created.SessionID)
		}
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "workspace.report_metadata" {
				return "busy"
			}
			return ""
		}
	})
	var second struct {
		SessionID string `json:"session_id"`
	}
	call(t, c, "session.create", map[string]any{"label": "still-ok"}, &second)
	if second.SessionID == "" {
		t.Fatal("create failed when the metadata report kept failing")
	}
}

// A fresh() whose snapshot was requested before a refresh committed must not
// revive bindings that refresh cleaned when the delayed reply arrives.
func TestFreshStaleSnapshotDoesNotReviveBindings(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	sid := b.IDs.NewRex("session")
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.snap.Workspaces[0].Tokens = map[string]string{tokenSession: sid}
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := b.IDs.Native(sid); !ok || got != "w1" {
		t.Fatalf("Native(%s) = (%q, %v), want (w1, true)", sid, got, ok)
	}

	var once sync.Once
	hold := make(chan struct{})
	reached := make(chan struct{})
	f.afterResult = func(method string, _ map[string]any) {
		if method != "session.snapshot" {
			return
		}
		block := false
		once.Do(func() { block = true })
		if block {
			close(reached)
			<-hold
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.fresh(t.Context())
		done <- err
	}()
	<-reached
	// The workspace closes while fresh holds a snapshot that still has it.
	f.edit(func(s *fakeState) {
		s.snap.Workspaces = nil
		s.snap.Tabs = nil
		s.snap.Panes = nil
		s.snap.Layouts = nil
		s.layouts = map[string]*jsonapi.LayoutNode{}
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.IDs.Native(sid); ok {
		t.Fatal("refresh did not unbind the closed workspace")
	}
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if native, ok := b.IDs.Native(sid); ok {
		t.Fatalf("stale fresh snapshot revived closed binding %s -> %s", sid, native)
	}
}

// An object bound at creation that vanishes before the first snapshot holding
// it does not stay bound.
func TestPendingBindingsClearedWhenMissing(t *testing.T) {
	f := newFakeHerdr(t)
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid, bid := b.IDs.NewRex("session"), b.IDs.NewRex("block")
	if !b.IDs.Bind("session", "gone-ws", sid) || !b.IDs.Bind("block", "gone-pane", bid) {
		t.Fatal("bind failed")
	}
	b.noteBinding("session", "gone-ws", sid)
	b.noteBinding("block", "gone-pane", bid)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.IDs.Bound("session", "gone-ws"); ok {
		t.Fatal("session binding survived missing from a snapshot requested after it")
	}
	if _, ok := b.IDs.Bound("block", "gone-pane"); ok {
		t.Fatal("block binding survived missing from a snapshot requested after it")
	}
}
