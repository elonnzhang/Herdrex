package hc

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

func TestInjectRexEnvLocalAndRemotePersist(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	fs.AddMachine(hcctl.Machine{Name: "gpu-node", Connected: true})
	b.Listeners = []backend.Listener{
		{Endpoint: "100.64.1.2:7389", Transport: "tcp", Primary: backend.Ptr(true)},
		{Endpoint: "127.0.0.1:7389", Transport: "tcp"},
	}

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "rexenv-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	const wantLocalServer = "http://127.0.0.1:7389"
	const wantRemoteServer = "http://100.64.1.2:7389"

	checkTermEnv := func(blockID, wantSession, wantServer string) {
		t.Helper()
		addr, ok := b.IDs.Native(blockID)
		if !ok {
			t.Fatalf("unknown block id %q", blockID)
		}
		env := fs.TermEnv(addr)
		if env["REX_SERVER"] != wantServer || env["REX_SESSION"] != wantSession || env["REX_BLOCK"] != blockID {
			t.Fatalf("term %s env = %+v, want REX_SERVER=%s REX_SESSION=%s REX_BLOCK=%s",
				addr, env, wantServer, wantSession, blockID)
		}
		if v, ok := env["TERM_PROGRAM"]; ok {
			t.Fatalf("term %s env set TERM_PROGRAM=%v, want hc's own", addr, v)
		}
		if v, ok := env["TERM_PROGRAM_VERSION"]; ok {
			t.Fatalf("term %s env set TERM_PROGRAM_VERSION=%v, want hc's own", addr, v)
		}
	}

	// 1. Unnamed session.create with nested split + second window.
	var created backend.SessionCreateResult
	if err := rc.Call(ctx, "session.create", map[string]any{
		"initial_windows": []any{
			map[string]any{
				"window_label": "w1",
				"layout": map[string]any{
					"split": map[string]any{
						"direction": "horizontal",
						"ratio":     0.5,
						"before":    map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"env": map[string]any{"CUSTOM": "1"}}}},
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
	if len(created.InitialWindows) != 2 || len(created.InitialWindows[0].BlockIDs) != 2 || len(created.InitialWindows[1].BlockIDs) != 1 {
		t.Fatalf("unexpected initial windows: %+v", created.InitialWindows)
	}
	allBlocks := []string{
		created.InitialWindows[0].BlockIDs[0],
		created.InitialWindows[0].BlockIDs[1],
		created.InitialWindows[1].BlockIDs[0],
	}
	for _, bid := range allBlocks {
		checkTermEnv(bid, created.SessionID, wantLocalServer)
	}
	// Custom caller env preserved on first block.
	firstAddr, _ := b.IDs.Native(allBlocks[0])
	if got := fs.TermEnv(firstAddr)["CUSTOM"]; got != "1" {
		t.Fatalf("CUSTOM env = %q, want 1", got)
	}

	// 2. session.new_window, session.new_split, session.new_layer.
	var nw backend.SessionNewWindowResult
	if err := rc.Call(ctx, "session.new_window", map[string]any{
		"session_id": created.SessionID,
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &nw); err != nil {
		t.Fatal(err)
	}
	checkTermEnv(nw.BlockIDs[0], created.SessionID, wantLocalServer)

	var sp backend.SessionNewSplitResult
	if err := rc.Call(ctx, "session.new_split", map[string]any{
		"session_id": created.SessionID,
		"anchor_id":  nw.BlockIDs[0],
		"direction":  "horizontal",
		"side":       "after",
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &sp); err != nil {
		t.Fatal(err)
	}
	checkTermEnv(sp.BlockIDs[0], created.SessionID, wantLocalServer)

	var lay backend.SessionNewLayerResult
	if err := rc.Call(ctx, "session.new_layer", map[string]any{
		"session_id": created.SessionID,
		"window_id":  *nw.WindowID,
		"bounds":     []float64{0.1, 0.1, 0.5, 0.5},
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &lay); err != nil {
		t.Fatal(err)
	}
	checkTermEnv(lay.BlockIDs[0], created.SessionID, wantLocalServer)

	// 3. Named session.create also injects matching REX_*.
	var named backend.SessionCreateResult
	if err := rc.Call(ctx, "session.create", map[string]any{
		"label": "named-work",
		"initial_windows": []any{
			map[string]any{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}}},
		},
	}, &named); err != nil {
		t.Fatal(err)
	}
	checkTermEnv(named.InitialWindows[0].BlockIDs[0], named.SessionID, wantLocalServer)

	// 4. Remote hc machine gets REX_SESSION, REX_BLOCK, and the non-loopback
	// Tailscale REX_SERVER (not 127.0.0.1).
	var remoteSess backend.SessionCreateResult
	if err := rc.Call(ctx, "session.create", map[string]any{
		"label": "@gpu-node/train",
		"initial_windows": []any{
			map[string]any{"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}}},
		},
	}, &remoteSess); err != nil {
		t.Fatal(err)
	}
	checkTermEnv(remoteSess.InitialWindows[0].BlockIDs[0], remoteSess.SessionID, wantRemoteServer)

	// 5. Transfer window from unnamed session (with bound rex.session_id) to named session:
	// target session keeps its own ID after restart.
	if err := rc.Call(ctx, "session.transfer_window", map[string]any{
		"session_id":    created.SessionID,
		"window_id":     created.InitialWindows[1].WindowID,
		"to_session_id": named.SessionID,
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 6. Restart recovery: a fresh Backend connected to the same hc daemon
	// restores the exact same session_id and block_ids from hc labels.
	client2 := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client2.Close() })
	b2 := New(client2, fs.CoreID(), "")
	t.Cleanup(b2.Close)
	if err := backend.Register(server.New(), b2); err != nil {
		t.Fatal(err)
	}
	if err := b2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := b2.IDs.Native(created.SessionID); !ok {
		t.Fatalf("restarted backend lost unnamed session id %s", created.SessionID)
	}
	if _, ok := b2.IDs.Native(named.SessionID); !ok {
		t.Fatalf("restarted backend lost named session id %s", named.SessionID)
	}
	for _, bid := range append(allBlocks, nw.BlockIDs[0], sp.BlockIDs[0], lay.BlockIDs[0], named.InitialWindows[0].BlockIDs[0], remoteSess.InitialWindows[0].BlockIDs[0]) {
		if _, ok := b2.IDs.Native(bid); !ok {
			t.Fatalf("restarted backend lost block id %s", bid)
		}
	}
}

func TestInjectRexEnvRemoteBridgeLoopbackOnly(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	b.Files = backend.LocalFiles{} // simulates --remote bridge
	b.Listeners = []backend.Listener{{Endpoint: "127.0.0.1:17389", Transport: "tcp", Primary: backend.Ptr(true)}}

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "remote-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	var created backend.SessionCreateResult
	if err := rc.Call(ctx, "session.create", map[string]any{
		"label": "remote-work",
	}, &created); err != nil {
		t.Fatal(err)
	}
	bid := created.InitialWindows[0].BlockIDs[0]
	addr, _ := b.IDs.Native(bid)
	env := fs.TermEnv(addr)
	// Loopback-only --remote omits unreachable REX_SERVER but still sets
	// REX_SESSION and REX_BLOCK, and leaves TERM_PROGRAM alone.
	if env["REX_SERVER"] != "" || env["REX_SESSION"] != created.SessionID || env["REX_BLOCK"] != bid {
		t.Fatalf("--remote loopback-only env = %+v", env)
	}
	if v, ok := env["TERM_PROGRAM"]; ok {
		t.Fatalf("--remote loopback-only env set TERM_PROGRAM=%v, want hc's own", v)
	}
}

// A block whose rex.session_id label is invalid or conflicts must not hide a
// valid label of another block in the same session.
func TestRefreshBindsSessionFromLaterBlock(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	valid := b.IDs.NewRex("session")
	// t1 carries an invalid id; t2 the valid one.
	fs.AddTerminal(hcctl.Terminal{Address: "t1", ID: "t1", CWD: "/tmp/s1", Labels: hcctl.Labels{
		"rex.session": "s1", "rex.window": "w1", "rex.session_id": "invalid",
	}})
	fs.AddTerminal(hcctl.Terminal{Address: "t2", ID: "t2", CWD: "/tmp/s1", Labels: hcctl.Labels{
		"rex.session": "s1", "rex.window": "w1", "rex.session_id": valid,
	}})
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	native, ok := b.IDs.Native(valid)
	if !ok {
		t.Fatalf("session id %s from the second block was not bound", valid)
	}
	if got := b.IDs.Rex("session", native); got != valid {
		t.Fatalf("Rex(session, %s) = %q, want %q", native, got, valid)
	}

	// A label that is a valid Rex id already bound to another session fails
	// without hiding the later valid already bound to this session.
	b2fs, b2, _ := startTestBackend(t, "")
	other := b2.IDs.NewRex("session")
	mine := b2.IDs.NewRex("session")
	// Bind `other` to a separate session key by refreshing first.
	b2fs.AddTerminal(hcctl.Terminal{Address: "o1", ID: "o1", CWD: "/tmp/o", Labels: hcctl.Labels{
		"rex.session": "other", "rex.window": "wo", "rex.session_id": other,
	}})
	if err := b2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	// The second session lists the other session's id first, then its own.
	b2fs.AddTerminal(hcctl.Terminal{Address: "m1", ID: "m1", CWD: "/tmp/m", Labels: hcctl.Labels{
		"rex.session": "mine", "rex.window": "wm1", "rex.session_id": other,
	}})
	b2fs.AddTerminal(hcctl.Terminal{Address: "m2", ID: "m2", CWD: "/tmp/m", Labels: hcctl.Labels{
		"rex.session": "mine", "rex.window": "wm2", "rex.session_id": mine,
	}})
	if err := b2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	native, ok = b2.IDs.Native(mine)
	if !ok {
		t.Fatalf("session id %s from the later block was not bound", mine)
	}
	if got := b2.IDs.Rex("session", native); got != mine {
		t.Fatalf("Rex(session, %s) = %q, want %q", native, got, mine)
	}
	if got, ok := b2.IDs.Native(other); !ok || got == native {
		t.Fatalf("Native(other) = (%q, %v), want the other session", got, ok)
	}
}
