package tmux

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// Agents report OSC 7501 in fields: what Claude Code 2.1.353 wrote at its
// folder trust prompt reaches Rex whole, as native Rex reports it, and
// state=clear removes the record.
func TestProgramStatusFields(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	main, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fake, "fake")
	sid := f.b.IDs.Rex("session", main.SessionID)
	bid := f.b.IDs.Rex("block", main.PaneID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	stream, err := f.conn.Terminal(f.ctx, sid, bid)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	streamReady(t, stream)

	fake.WriteOutput(main.PaneID, []byte("\x1b]7501;state=blocked:app=claude-code:kind=permission:msg=dHJ1c3QgdGhpcyBmb2xkZXI=\x07"))
	ev := f.ev.wait(t, "block_event/program_status_changed", "claude-code")
	var changed struct {
		Record map[string]any `json:"record"`
	}
	if err := json.Unmarshal(ev.payload, &changed); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"state": "blocked", "kind": "permission", "app": "claude-code", "effective_app": "claude-code", "msg": "trust this folder"}
	for k, v := range want {
		if changed.Record[k] != v {
			t.Errorf("program_status_changed record[%s] = %v, want %q (record %v)", k, changed.Record[k], v, changed.Record)
		}
	}

	var st backend.TerminalProgramStatusResult
	f.must(t, "block.method", map[string]any{"session_id": sid, "block_id": bid, "method": "program_status"}, &st)
	if len(st.Records) != 1 {
		t.Fatalf("program_status = %+v, want one record", st)
	}
	r := st.Records[0]
	if r.State != "blocked" || backend.Val(r.Kind) != "permission" || backend.Val(r.App) != "claude-code" || backend.Val(r.EffectiveApp) != "claude-code" || backend.Val(r.Msg) != "trust this folder" {
		t.Errorf("program_status record = state %q kind %q app %q effective_app %q msg %q",
			r.State, backend.Val(r.Kind), backend.Val(r.App), backend.Val(r.EffectiveApp), backend.Val(r.Msg))
	}

	// Rex sends an event for every report, even one that changes nothing.
	fake.WriteOutput(main.PaneID, []byte("\x1b]7501;state=blocked:app=claude-code:kind=permission:msg=dHJ1c3QgdGhpcyBmb2xkZXI=\x1b\\"))
	deadline := time.Now().Add(5 * time.Second)
	for f.ev.count("block_event/program_status_changed", "claude-code") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("a repeated report sent no second program_status_changed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	fake.WriteOutput(main.PaneID, []byte("\x1b]7501;state=clear:app=claude-code\x1b\\"))
	f.ev.wait(t, "block_event/program_status_removed", `"reason":"clear"`)
	f.must(t, "block.method", map[string]any{"session_id": sid, "block_id": bid, "method": "program_status"}, &st)
	if len(st.Records) != 0 {
		t.Errorf("program_status after clear = %+v, want none", st)
	}
}

// tmux titles a pane with the host name until a program sets a title. Rex
// has no title then, so the host name is no title.
func TestHostNameIsNoTitle(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	fake.Host = "box.local"
	main, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetPaneTitle(main.PaneID, "box.local")
	f := newFixture(t, fake, "fake")
	sid := f.b.IDs.Rex("session", main.SessionID)
	bid := f.b.IDs.Rex("block", main.PaneID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	title := func() string {
		t.Helper()
		var r backend.TerminalTitleResult
		f.must(t, "block.method", map[string]any{"session_id": sid, "block_id": bid, "method": "title"}, &r)
		return r.Title
	}
	if got := title(); got != "" {
		t.Errorf("title = %q, want none", got)
	}
	fake.SetPaneTitle(main.PaneID, "π - work")
	if err := f.b.Refresh(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.ev.wait(t, "block_event/title_changed", "π - work")
	if got := title(); got != "π - work" {
		t.Errorf("title = %q, want π - work", got)
	}
}
