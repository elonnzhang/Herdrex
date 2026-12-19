package herdr

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// Herdr tells of no program starting in a pane unless its title or
// directory changes, so the bridge reads the foreground of attached
// sessions' panes on its own, as native Rex sends process_changed when btop
// starts.
func TestProcessChangedOnProgramStart(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "sh", "argv": []string{"-sh"}, "cwd": "/tmp"}},
		}}
	})
	b, conn := newRexBridge(t, f)
	b.ForegroundEvery = 20 * time.Millisecond
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", P{"session_id": b.IDs.Rex("session", "w1")}, nil)

	f.edit(func(s *fakeState) {
		s.procs["w1:p1"] = map[string]any{
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}},
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, e := range drain(t, conn) {
			var p struct {
				Foreground map[string]any `json:"foreground"`
			}
			if e.Name == "block_event/process_changed" && json.Unmarshal(e.Payload, &p) == nil && p.Foreground["argv0"] == "btop" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no process_changed for btop")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Herdr names the agents it detects by its own ids. The ones Rex knows by
// another name, as the program reports itself with OSC 7501, get that name
// as app: Claude Code reports claude-code, pi reports pi. Agents whose
// report is not known get no app.
func TestStatusRecordApp(t *testing.T) {
	b := registered("/tmp/hx-no-herdr.sock")
	for _, c := range []struct{ agent, app string }{
		{"claude", "claude-code"},
		{"pi", "pi"},
		{"codex", ""},
		{"", ""},
	} {
		rec := b.statusRecord(jsonapi.Pane{ID: "w1:p1", AgentStatus: "blocked", Agent: c.agent})
		if rec == nil {
			t.Fatalf("agent %q: no record", c.agent)
		}
		app, _ := rec["app"].(string)
		eff, _ := rec["effective_app"].(string)
		if app != c.app || eff != c.app {
			t.Errorf("agent %q: app %q effective_app %q, want %q", c.agent, app, eff, c.app)
		}
	}
}

// For pi, Herdr 0.9.5's pane.process_info gave argv0 and no argv: the
// foreground's argv0 is that.
func TestProcessArgv0WithoutArgv(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 76024, "foreground_process_group_id": 76035,
			"foreground_processes": []map[string]any{{"argv0": "pi", "cwd": "/private/tmp/hxcmp/work", "name": "node", "pid": 76035}},
		}}
	})
	b, conn := newRexBridge(t, f)
	sid, block := b.IDs.Rex("session", "w1"), b.IDs.Rex("block", "w1:p1")
	call(t, conn, "session.attach", P{"session_id": sid}, nil)
	var p struct {
		Foreground map[string]any `json:"foreground"`
	}
	call(t, conn, "block.method", P{"session_id": sid, "block_id": block, "method": "process"}, &p)
	if p.Foreground["argv0"] != "pi" || p.Foreground["name"] != "node" {
		t.Fatalf("foreground = %v, want argv0 pi name node", p.Foreground)
	}
}

// A status record names the foreground process the bridge last reported
// for the pane as its owner, as native Rex names the foreground when the
// report came.
func TestStatusRecordOwner(t *testing.T) {
	b := registered("/tmp/hx-no-herdr.sock")
	block := b.IDs.Rex("block", "w1:p1")
	b.mu.Lock()
	b.procs[block] = proc{gen: 2, pid: 41, name: "2.1.353", argv0: "claude"}
	b.mu.Unlock()
	rec := b.statusRecord(jsonapi.Pane{ID: "w1:p1", AgentStatus: "blocked", Agent: "claude"})
	owner, _ := rec["owner"].(map[string]any)
	if owner["pid"] != 41 || owner["name"] != "2.1.353" {
		t.Fatalf("owner = %v, want pid 41 name 2.1.353", rec["owner"])
	}
	if rec := b.statusRecord(jsonapi.Pane{ID: "w2:p9", AgentStatus: "idle", Agent: "pi"}); rec["owner"] != nil {
		t.Errorf("owner of a pane with no process reported = %v, want none", rec["owner"])
	}
}
