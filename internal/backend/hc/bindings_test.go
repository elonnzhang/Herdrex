package hc

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

func TestCreateExitBeforeFirstRefresh(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.Listeners = []backend.Listener{{Transport: "tcp", Endpoint: "127.0.0.1:7390"}}
	client := &server.Client{ID: "creator"}
	create := func() *backend.SessionCreateResult {
		t.Helper()
		r, err := b.SessionCreate(t.Context(), client, &backend.SessionCreateParams{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	fs.ExitNextRun()
	first := create()
	for _, id := range []string{first.SessionID, first.InitialWindows[0].BlockIDs[0]} {
		if n, ok := b.IDs.Native(id); ok {
			t.Errorf("exited %s still resolves to %q", id, n)
		}
	}
	if owner := b.Owner(first.InitialWindows[0].BlockIDs[0]); owner != "" {
		t.Errorf("exited terminal still owned by %q", owner)
	}
	second := create()
	if owner := b.Owner(second.InitialWindows[0].BlockIDs[0]); owner != client.ID {
		t.Errorf("replacement owner = %q, want %q", owner, client.ID)
	}
	if second.SessionID == first.SessionID {
		t.Error("recreated session reused the exited session id")
	}
	if env := fs.TermEnv("t2"); env["REX_SESSION"] != second.SessionID || env["REX_BLOCK"] != second.InitialWindows[0].BlockIDs[0] {
		t.Fatalf("replacement terminal env = %v, create returned %+v", env, second)
	}
}

func TestCreateBindingConflict(t *testing.T) {
	for _, tc := range []struct{ kind, native string }{{"session", "\x00dir:~"}, {"block", "t1"}} {
		t.Run(tc.kind, func(t *testing.T) {
			fs, b, _ := startTestBackend(t, "")
			b.SetHome(t.TempDir())
			b.Listeners = []backend.Listener{{Transport: "tcp", Endpoint: "127.0.0.1:7390"}}
			id := b.IDs.NewRex(tc.kind)
			if !b.IDs.Bind(tc.kind, tc.native, id) {
				t.Fatal("could not bind test id")
			}
			if r, err := b.SessionCreate(t.Context(), nil, &backend.SessionCreateParams{}); err == nil {
				t.Fatalf("create succeeded with conflicting %s binding: %+v", tc.kind, r)
			}
			if n, ok := b.IDs.Native(id); !ok || n != tc.native {
				t.Errorf("conflicting binding was dropped")
			}
			if term, ok := fs.TerminalSnapshot("t1"); ok && term.State == "live" {
				t.Error("hidden terminal not killed on conflict")
			}
		})
	}
}

// A session can outlive its first terminal when session.create starts several windows.
func TestCreateFirstWindowExitsBeforeRefresh(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.Listeners = []backend.Listener{{Transport: "tcp", Endpoint: "127.0.0.1:7390"}}
	fs.ExitNextRun()
	r, err := b.SessionCreate(t.Context(), nil, &backend.SessionCreateParams{
		InitialWindows: []backend.InitialWindow{{}, {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.IDs.Native(r.InitialWindows[0].BlockIDs[0]); ok {
		t.Error("exited first window still has a block binding")
	}
	env := fs.TermEnv("t2")
	bid := r.InitialWindows[1].BlockIDs[0]
	if env["REX_SESSION"] != r.SessionID || env["REX_BLOCK"] != bid || b.BlockSessionID(bid) != r.SessionID {
		t.Fatalf("surviving window env = %v, block session = %q, create returned %+v", env, b.BlockSessionID(bid), r)
	}
}
