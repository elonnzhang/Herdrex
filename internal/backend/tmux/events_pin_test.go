package tmux

import (
	"encoding/base64"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/backend/eventpin"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// The events tmux sends to Rex for a fixed run of changes, as JSON, match
// testdata/events.json.
func TestEventsPin(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	ctx := t.Context()
	main, err := fake.NewSession(ctx, tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp/pin", Argv: []string{"zsh"}})
	if err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	b.Notify = true
	b.Hostname = "pinhost"
	t.Cleanup(b.Close)
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	r := eventpin.Attach(t, srv, b.IDs.Native)
	sid := b.IDs.Rex("session", main.SessionID)
	block := b.IDs.Rex("block", main.PaneID)
	refresh := func(name string, fn func()) {
		t.Helper()
		fn()
		if err := b.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		r.Step(t, name)
	}

	refresh("title", func() { fake.SetPaneTitle(main.PaneID, "vim notes") })
	refresh("foreground", func() {
		fake.SetForeground(main.PaneID, tmuxctl.Foreground{PID: 77, Name: "nvim", Argv0: "nvim"})
		fake.SetPaneProcess(main.PaneID, 77, "nvim")
	})
	b.paneStatus(main.PaneID, "state=blocked:app=claude-code:kind=permission:msg=QWxsb3c/")
	r.Step(t, "status blocked")
	b.paneStatus(main.PaneID, "state=working:app=claude-code:title=YnVpbGQ=")
	r.Step(t, "status working")
	r.Result(t, "program_status result", sid, block, "program_status")
	r.Result(t, "process result", sid, block, "process")
	b.paneStatus(main.PaneID, "state=clear")
	r.Step(t, "status clear")
	b.paneStatus(main.PaneID, "state=clear")
	r.Step(t, "status clear again")

	b.emitClipboard(main.PaneID, block, base64.StdEncoding.EncodeToString([]byte("copied")))
	r.Step(t, "clipboard")

	// The window's own size: a new one would reach tmux a moment later.
	r.RexScenario(t, sid, block, 160, 48)

	second, err := fake.NewSession(ctx, tmuxctl.SpawnParams{SessionName: "second", CWD: "/tmp/pin", Argv: []string{"zsh"}})
	if err != nil {
		t.Fatal(err)
	}
	refresh("new session", func() {})
	b.paneStatus(second.PaneID, "state=done:app=pi")
	refresh("new pane", func() {
		if _, err := fake.SplitWindow(ctx, tmuxctl.SpawnParams{TargetPane: second.PaneID, CWD: "/tmp/pin/sub", Argv: []string{"zsh"}}); err != nil {
			t.Fatal(err)
		}
	})
	refresh("pane exits", func() {
		if err := fake.ExitPane(second.PaneID); err != nil {
			t.Fatal(err)
		}
	})
	refresh("session gone", func() {
		if err := fake.KillSession(ctx, second.SessionID); err != nil {
			t.Fatal(err)
		}
	})
	r.Do(t, "destroy", "session.destroy", map[string]any{"session_id": sid}, nil)
	r.Check(t, "events")
}
