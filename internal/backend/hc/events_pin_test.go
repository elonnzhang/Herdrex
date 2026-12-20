package hc

import (
	"encoding/base64"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/backend/eventpin"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// The events hc sends to Rex for a fixed run of changes, as JSON, match
// testdata/events.json.
func TestEventsPin(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	b.PersistDoc = false
	b.Notify = true
	b.Hostname = "pinhost"
	// The fake's pids are not this machine's processes.
	b.Procs.Describe = func(int) (util.ProcessInfo, error) { return util.ProcessInfo{}, util.ErrNoForeground }
	t.Cleanup(b.Close)
	ms := int64(1700000000000)
	addr := fs.AddTerminal(hcctl.Terminal{
		Address: "pin1", ID: "pin1", CWD: "/tmp/pin", State: "live", PID: 40,
		Argv:       []string{"/bin/zsh"},
		Foreground: &hcctl.Foreground{PID: 41, Name: "zsh", Argv: []string{"-zsh"}},
	})
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	r := eventpin.Attach(t, srv, b.IDs.Native)
	sid := b.sessionIDForAddr(addr)
	block := b.IDs.Rex("block", addr)
	refresh := func(name string, fn func(*hcctl.Terminal)) {
		t.Helper()
		fs.UpdateTerminal(addr, fn)
		if err := b.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		r.Step(t, name)
	}

	refresh("title", func(x *hcctl.Terminal) { x.Title = "vim notes" })
	refresh("pwd", func(x *hcctl.Terminal) { x.CWD = "/tmp/pin/sub" })
	refresh("foreground", func(x *hcctl.Terminal) {
		x.Foreground = &hcctl.Foreground{PID: 77, Name: "nvim", CWD: "/tmp/pin/sub", Argv: []string{"nvim", "x.go"}}
	})
	refresh("status blocked", func(x *hcctl.Terminal) {
		x.Status = hcctl.Status{State: "blocked", App: "claude-code", Kind: "permission", Msg: "Allow?"}
		x.StatusMS = &ms
	})
	refresh("status working", func(x *hcctl.Terminal) {
		x.Status = hcctl.Status{State: "working", App: "claude-code"}
	})
	r.Result(t, "program_status result", b.sessionIDForAddr(addr), block, "program_status")
	r.Result(t, "process result", b.sessionIDForAddr(addr), block, "process")
	refresh("status gone", func(x *hcctl.Terminal) { x.Status = hcctl.Status{} })
	refresh("no foreground", func(x *hcctl.Terminal) { x.Foreground = nil })

	sid = b.sessionIDForAddr(addr)
	b.ClipboardWritten(sid, block, base64.StdEncoding.EncodeToString([]byte("copied")))
	r.Step(t, "clipboard")
	b.ClipboardWritten(sid, block, "")
	r.Step(t, "empty clipboard")

	// The directory names the session, so the block may have moved.
	sid = b.sessionIDForAddr(addr)
	r.RexScenario(t, sid, block, 100, 30)

	addr2 := fs.AddTerminal(hcctl.Terminal{
		Address: "pin2", ID: "pin2", CWD: "/tmp/pin", State: "live", PID: 50, Title: "second",
		Argv:       []string{"/bin/zsh"},
		Foreground: &hcctl.Foreground{PID: 51, Name: "zsh", CWD: "/tmp/pin"},
		Status:     hcctl.Status{State: "working", App: "pi"},
		StatusMS:   &ms,
	})
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	r.Step(t, "new terminal")
	fs.ExitTerminal(addr2, 3, "")
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	r.Step(t, "terminal exits")

	r.Do(t, "destroy", "session.destroy", map[string]any{"session_id": sid}, nil)
	r.Check(t, "events")
}
