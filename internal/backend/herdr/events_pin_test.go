package herdr

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/backend/eventpin"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// The events Herdr sends to Rex for a fixed run of changes, as JSON, match
// testdata/events.json.
func TestEventsPin(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "zsh", "argv": []string{"-zsh"}, "cwd": "/tmp/pin"}},
		}}
	})
	b := registered(f.api)
	b.Notify = true
	b.Hostname = "pinhost"
	// The fake's pids are not this machine's processes.
	b.Procs.Describe = func(int) (util.ProcessInfo, error) { return util.ProcessInfo{}, util.ErrNoForeground }
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	r := eventpin.Attach(t, b.Srv, b.IDs.Native)
	sid, block := b.IDs.Rex("session", "w1"), b.IDs.Rex("block", "w1:p1")
	pane := func(fn func(p *jsonapi.Pane)) func(*fakeState) {
		return func(s *fakeState) {
			for i := range s.snap.Panes {
				if s.snap.Panes[i].ID == "w1:p1" {
					fn(&s.snap.Panes[i])
				}
			}
		}
	}
	refresh := func(name string, change func(*fakeState)) {
		t.Helper()
		f.edit(change)
		if err := b.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		r.Step(t, name)
	}

	refresh("title", pane(func(p *jsonapi.Pane) { p.TerminalTitle = "vim notes" }))
	refresh("pwd and foreground", func(s *fakeState) {
		pane(func(p *jsonapi.Pane) { p.CWD = "/tmp/pin/sub" })(s)
		s.procs["w1:p1"] = map[string]any{
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{
				{"pid": 100, "name": "zsh", "argv": []string{"-zsh"}, "cwd": "/tmp/pin/sub"},
				{"pid": 101, "name": "2.1.353", "argv0": "claude", "cwd": "/tmp/pin/sub"},
			},
		}
	})
	refresh("status blocked", pane(func(p *jsonapi.Pane) { p.AgentStatus, p.Agent, p.DisplayAgent = "blocked", "claude", "Claude" }))
	r.Result(t, "program_status result", sid, block, "program_status")
	r.Result(t, "process result", sid, block, "process")
	refresh("status working", pane(func(p *jsonapi.Pane) { p.AgentStatus = "working" }))
	refresh("status unknown", pane(func(p *jsonapi.Pane) { p.AgentStatus = "unknown" }))
	refresh("foreground gone", func(s *fakeState) {
		pane(func(p *jsonapi.Pane) { p.TerminalTitle = "" })(s)
		s.procs["w1:p1"] = map[string]any{"shell_pid": 100, "foreground_process_group_id": 0, "foreground_processes": []map[string]any{}}
	})

	b.paneBell("w1:p1")
	r.Step(t, "bell")
	b.paneClipboard("w1:p1", base64.StdEncoding.EncodeToString([]byte("copied")))
	r.Step(t, "clipboard")
	b.paneClipboard("w1:p1", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 70<<10))))
	r.Step(t, "large clipboard")

	r.RexScenario(t, sid, block, 100, 30)

	refresh("new workspace", func(s *fakeState) {
		s.addWorkspace("w2", "second")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	refresh("new tab and pane", func(s *fakeState) {
		s.addTab("w2", "w2:t2", "w2:p2", "w2:p3")
		s.snap.Workspaces[len(s.snap.Workspaces)-1].ActiveTabID = "w2:t2"
	})
	b.paneExited(json.RawMessage(`{"pane_id":"w2:p3"}`))
	r.Step(t, "pane exits")
	refresh("pane closes", func(s *fakeState) { s.snap.Panes = deletePane(s.snap.Panes, "w2:p3") })
	refresh("tab closes", func(s *fakeState) {
		s.snap.Panes = deletePane(s.snap.Panes, "w2:p2")
		s.snap.Tabs = s.snap.Tabs[:len(s.snap.Tabs)-1]
		s.snap.Workspaces[len(s.snap.Workspaces)-1].ActiveTabID = "w2:t1"
	})
	refresh("workspaces swap", func(s *fakeState) {
		w := s.snap.Workspaces
		w[0], w[1] = w[1], w[0]
	})
	refresh("workspace gone", func(s *fakeState) {
		s.snap.Workspaces = s.snap.Workspaces[1:]
		s.snap.Panes = deletePane(s.snap.Panes, "w2:p1")
		s.snap.Tabs = s.snap.Tabs[:1]
	})
	r.Check(t, "events")
}

// A drag selects text and sends selection_copied: with the text when it is
// small, with a blob id when it is not.
func TestSelectionEventsPin(t *testing.T) {
	text := "hello"
	f := newRecordHerdr(t, func(c herdrCall) string {
		switch c.Method {
		case "pane.get":
			return `{"type":"pane_info","pane":{"pane_id":"w1:p1","workspace_id":"w1","tab_id":"w1:t1","scroll":{"offset_from_bottom":10,"max_offset_from_bottom":100}}}`
		case "pane.selection.read":
			raw, _ := json.Marshal(text)
			return `{"type":"pane_selection","text":` + string(raw) + `}`
		}
		return ""
	})
	b, conn := f.connect(t)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", "w1")
	call(t, conn, "session.attach", backend.P{"session_id": sid}, nil)
	// selection_copied goes only to the client that selected.
	r := eventpin.Listen(t, b.Srv, conn, sid, b.IDs.Native)
	drag := func(name string) {
		t.Helper()
		for _, m := range []map[string]any{
			{"action": "press", "button": "left", "x": 2, "y": 1},
			{"action": "motion", "buttons": map[string]any{"left": true}, "x": 5, "y": 3},
			{"action": "release", "button": "left", "x": 5, "y": 3},
		} {
			if err := event(t, b, conn, "mouse", m); err != nil {
				t.Fatal(err)
			}
		}
		r.Step(t, name)
	}
	drag("small selection")
	text = ""
	drag("empty selection")
	text = strings.Repeat("y", 70<<10)
	drag("large selection")
	r.Check(t, "selection_events")
}
