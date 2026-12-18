package hc

import (
	"encoding/json"
	"testing"
	"time"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Rex picks a pane's agent icon from the foreground process's argv0. hc
// reports it as foreground.argv; the foreground name is often useless (Claude
// Code's process title is its version, e.g. "2.1.352").
func TestForegroundArgv0ReachesRex(t *testing.T) {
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
		Foreground: &hcctl.Foreground{PID: 41, Name: "2.1.352", Argv: []string{"claude", "--resume"}},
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

	var proc struct {
		Foreground map[string]any `json:"foreground"`
	}
	if err := c.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": block, "method": "process"}, &proc); err != nil {
		t.Fatalf("process: %v", err)
	}
	if got := proc.Foreground["argv0"]; got != "claude" {
		t.Fatalf("process.foreground.argv0 = %v, want claude", got)
	}

	fs.UpdateTerminal(addr, func(x *hcctl.Terminal) {
		x.Foreground = &hcctl.Foreground{PID: 77, Name: "nvim", Argv: []string{"nvim", "x.go"}}
	})
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-c.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if json.Unmarshal(ev.Payload, &se) != nil || se.Event.Type != "block_event" {
				continue
			}
			var be rex.BlockEvent
			if json.Unmarshal(se.Event.Payload, &be) != nil || be.Name != "process_changed" {
				continue
			}
			var p struct {
				Foreground map[string]any `json:"foreground"`
			}
			if err := json.Unmarshal(be.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if got := p.Foreground["argv0"]; got != "nvim" {
				t.Fatalf("process_changed.foreground.argv0 = %v, want nvim", got)
			}
			return
		case <-deadline:
			t.Fatal("no process_changed event")
		}
	}
}
