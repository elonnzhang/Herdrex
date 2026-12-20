package hc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

// A session whose last window moves to another session stays, with no
// windows, as native Rex keeps it: session.transfer_window of the last
// window returned the source's next revision, session.list still named the
// session, and its view had no windows, after window_closed and an
// active_window_changed with no window. session.destroy then ends it.
func TestTransferLastWindowKeepsSession(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	b := New(hcctl.NewSocketClient(fs.Socket()), "core", "")
	b.PersistDoc = false
	t.Cleanup(b.Close)
	fs.AddTerminal(hcctl.Terminal{CWD: "/tmp/projA", State: "live", Argv: []string{"zsh"}})
	fs.AddTerminal(hcctl.Terminal{CWD: "/tmp/projB", State: "live", Argv: []string{"zsh"}})
	c, _ := dialTestBackend(t, b)
	call := func(method string, p, out any) {
		t.Helper()
		if err := c.Call(t.Context(), method, p, out); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	var list struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	call("session.list", nil, &list)
	if len(list.Sessions) != 2 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}
	from, to := list.Sessions[0].ID, list.Sessions[1].ID
	var view struct {
		Revision int64 `json:"revision"`
		Windows  []struct {
			ID string `json:"window_id"`
		} `json:"windows"`
	}
	call("session.view", map[string]any{"session_id": from}, &view)
	call("session.attach", map[string]any{"session_id": from}, nil)
	before := view.Revision
	var res struct {
		Revision   int64 `json:"revision"`
		ToRevision int64 `json:"to_revision"`
	}
	call("session.transfer_window", map[string]any{"session_id": from, "window_id": view.Windows[0].ID, "to_session_id": to}, &res)
	if res.Revision <= before {
		t.Fatalf("revision = %d; want more than %d", res.Revision, before)
	}
	call("session.list", nil, &list)
	if len(list.Sessions) != 2 || list.Sessions[0].ID != from {
		t.Fatalf("sessions after transfer = %+v; want %s kept first", list.Sessions, from)
	}
	view.Windows = nil
	call("session.view", map[string]any{"session_id": from}, &view)
	if len(view.Windows) != 0 || view.Revision != res.Revision {
		t.Fatalf("view = %+v; want no windows at revision %d", view, res.Revision)
	}
	waitEvent(t, c, from, "active_window_changed", `{}`)

	// A new window fills it again.
	var nw struct {
		WindowID string `json:"window_id"`
	}
	call("session.new_window", map[string]any{"session_id": from, "layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}}}, &nw)
	view.Windows = nil
	call("session.view", map[string]any{"session_id": from}, &view)
	if len(view.Windows) != 1 || view.Windows[0].ID != nw.WindowID {
		t.Fatalf("view after new_window = %+v; want window %s", view, nw.WindowID)
	}

	call("session.destroy", map[string]any{"session_id": from}, nil)
	call("session.list", nil, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != to {
		t.Fatalf("sessions after destroy = %+v", list.Sessions)
	}
}

// waitEvent waits for a session event of typ for session sid whose payload
// is want.
func waitEvent(t *testing.T, c *rexcli.Conn, sid, typ, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	var seen []string
	for {
		select {
		case ev := <-c.Events():
			var se rex.SessionEvent
			if ev.Type != "session_event" || json.Unmarshal(ev.Payload, &se) != nil || se.SessionID != sid {
				continue
			}
			if se.Event.Type == typ {
				if string(se.Event.Payload) == want {
					return
				}
				seen = append(seen, string(se.Event.Payload))
			}
		case <-timeout:
			t.Fatalf("no %s %s for %s; saw %s", typ, want, sid, strings.Join(seen, " "))
		}
	}
}
