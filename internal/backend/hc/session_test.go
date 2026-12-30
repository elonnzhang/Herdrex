package hc

import (
	"fmt"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/backend/bench"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// One window and one shell per session, as seen after the first refresh.
func watchedSessions(t testing.TB, n int) (*Backend, string) {
	t.Helper()
	fake, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fake.Close() })
	for i := range n {
		fake.AddTerminal(hcctl.Terminal{
			Labels:     hcctl.Labels{"rex.session": fmt.Sprintf("shell-%04d", i)},
			PID:        1000 + i,
			CWD:        "/tmp",
			Foreground: &hcctl.Foreground{PID: 1000 + i, Name: "zsh"},
		})
	}
	client := hcctl.NewSocketClient(fake.Socket())
	t.Cleanup(func() { client.Close() })
	h := New(client, "test", "")
	h.PersistDoc = false
	h.Procs.Identify = func(int) (util.ProcessID, error) { return util.ProcessID{}, nil }
	t.Cleanup(h.Close)
	if err := backend.Register(server.New(), h); err != nil {
		t.Fatal(err)
	}
	if err := h.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.watching.Store(true)
	return h, h.world.Sessions[n-1].Key
}

func TestSessionViewAndBumpSkipProcessLookups(t *testing.T) {
	h, key := watchedSessions(t, 2)
	var lookups int
	h.Procs.Identify = func(int) (util.ProcessID, error) {
		lookups++
		return util.ProcessID{}, nil
	}
	first := h.world.Sessions[0].Key
	other := h.rev(first)
	before := h.rev(key)
	rev := h.bump(key)
	v, err := h.SessionView(t.Context(), nil, &backend.SessionViewParams{SessionID: h.IDs.Rex("session", key)})
	if err != nil || backend.Val(v.Label) != "shell-0001" || v.Revision != rev || rev <= before || h.rev(first) != other {
		t.Fatalf("view = %+v, %v, revisions %d -> %d, other %d -> %d", v, err, before, rev, other, h.rev(first))
	}
	if lookups != 0 {
		t.Errorf("view and bump looked up %d processes, want 0", lookups)
	}
}

func BenchmarkWatchedSession(b *testing.B) {
	for _, n := range []int{8, 128, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h, key := watchedSessions(b, n)
			sid := h.IDs.Rex("session", key)
			bench.Session(b, h, sid, fmt.Sprintf("shell-%04d", n-1), func() int64 { return h.bump(key) })
			block := h.IDs.Rex("block", h.world.BySess[key].Windows[0].Primary)
			bench.TerminalSize(b, h.Srv, block, 80, 24)
		})
	}
}
