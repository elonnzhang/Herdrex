package hc

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

// hc reports the app, kind and message of a program's OSC 7501 report. Rex
// gives them in program_status, with effective_app and the foreground
// process as owner, as native Rex does for Claude Code at its folder trust
// prompt.
func TestStatusRecordFields(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	b.PersistDoc = false
	t.Cleanup(b.Close)
	addr := fs.AddTerminal(hcctl.Terminal{
		Address: "t1", ID: "t1", CWD: "/tmp", State: "live", PID: 40,
		Argv:       []string{"/bin/zsh"},
		Foreground: &hcctl.Foreground{PID: 41, Name: "2.1.353", Argv: []string{"claude"}},
		Status:     hcctl.Status{State: "blocked", App: "claude-code", Kind: "permission", Msg: "trust this folder"},
	})
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	block := b.IDs.Rex("block", addr)
	c, _ := dialTestBackend(t, b)
	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	var st backend.TerminalProgramStatusResult
	if err := c.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": block, "method": "program_status"}, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Records) != 1 {
		t.Fatalf("program_status = %+v, want one record", st)
	}
	r := st.Records[0]
	if r.State != "blocked" || backend.Val(r.App) != "claude-code" || backend.Val(r.EffectiveApp) != "claude-code" || backend.Val(r.Kind) != "permission" || backend.Val(r.Msg) != "trust this folder" {
		t.Errorf("record = state %q app %q effective_app %q kind %q msg %q", r.State, backend.Val(r.App), backend.Val(r.EffectiveApp), backend.Val(r.Kind), backend.Val(r.Msg))
	}
	if r.Owner == nil || r.Owner.PID != 41 || r.Owner.Name != "2.1.353" {
		t.Errorf("owner = %+v, want pid 41 name 2.1.353", r.Owner)
	}

	// A new message is a new report, which Rex hears of.
	fs.UpdateTerminal(addr, func(x *hcctl.Terminal) {
		x.Status = hcctl.Status{State: "blocked", App: "claude-code", Kind: "question", Msg: "pick one"}
	})
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": block, "method": "program_status"}, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Records) != 1 || backend.Val(st.Records[0].Kind) != "question" || backend.Val(st.Records[0].Msg) != "pick one" {
		t.Errorf("program_status after a new message = %+v", st)
	}
}
