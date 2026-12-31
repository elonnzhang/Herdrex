package tmux

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func TestColdRefreshRejectsConflictingRexOptions(t *testing.T) {
	ctx := t.Context()
	fake := tmuxctl.NewFakeServer()
	for _, name := range []string{"one", "two"} {
		if _, err := fake.NewSession(ctx, tmuxctl.SpawnParams{SessionName: name}); err != nil {
			t.Fatal(err)
		}
	}
	previous := backend.NewIDs("tmux/cold")
	sid := previous.Rex("session", "$1")
	bid := previous.Rex("block", "%1")
	if err := fake.SetOption(ctx, "session", "$0", "@rex_session_id", sid); err != nil {
		t.Fatal(err)
	}
	if err := fake.SetOption(ctx, "pane", "%0", "@rex_block_id", bid); err != nil {
		t.Fatal(err)
	}
	b := New(fake, "cold")
	t.Cleanup(b.Close)
	if err := backend.Register(server.New(), b); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if b.IDs.Rex("session", "$0") == sid || b.IDs.Rex("session", "$1") != sid {
		t.Errorf("session option stole %s from $1", sid)
	}
	if b.IDs.Rex("block", "%0") == bid || b.IDs.Rex("block", "%1") != bid {
		t.Errorf("pane option stole %s from %%1", bid)
	}
}
