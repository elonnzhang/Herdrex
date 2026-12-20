package herdr

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/util"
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
	groups := &groupStandIn{groups: map[int]int{100: 100}}
	b, conn := newRexBridge(t, f)
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 20 * time.Millisecond
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)

	f.edit(func(s *fakeState) {
		s.procs["w1:p1"] = map[string]any{
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}},
		}
	})
	groups.set(100, 101)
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

// For a Herdr on this machine the bridge asks Herdr for a pane's processes
// only when the foreground process group of the pane's terminal changed,
// which it reads itself from the shell's pid.
func TestForegroundReadsFollowGroup(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "sh", "argv": []string{"-sh"}, "cwd": "/tmp"}},
		}}
	})
	groups := &groupStandIn{groups: map[int]int{100: 100}}
	b, conn := newRexBridge(t, f)
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 10 * time.Millisecond
	b.ForegroundFullEvery = time.Hour
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
	procReads := func() (n int) {
		f.edit(func(s *fakeState) { n = s.procReads })
		return n
	}
	var changed []string // the argv0 of each process_changed
	collect := func() {
		for _, e := range drain(t, conn) {
			var p struct {
				Foreground map[string]any `json:"foreground"`
			}
			if e.Name == "block_event/process_changed" && json.Unmarshal(e.Payload, &p) == nil {
				argv0, _ := p.Foreground["argv0"].(string)
				changed = append(changed, argv0)
			}
		}
	}

	groups.waitReads(t, 5)
	base := procReads()
	groups.waitReads(t, groups.count()+20)
	if n := procReads() - base; n != 0 {
		t.Fatalf("%d pane.process_info calls over 20 sweeps with the same group, want none", n)
	}

	f.edit(func(s *fakeState) {
		s.procs["w1:p1"] = map[string]any{
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}},
		}
	})
	groups.set(100, 101)
	deadline := time.Now().Add(5 * time.Second)
	for collect(); len(changed) == 0 || changed[len(changed)-1] != "btop"; collect() {
		if time.Now().After(deadline) {
			t.Fatalf("process_changed %v, want one for btop", changed)
		}
		time.Sleep(10 * time.Millisecond)
	}
	groups.waitReads(t, groups.count()+20)
	collect()
	// Once in the new group, and once more in case the first came before
	// the program's exec.
	if n := procReads() - base; n != 2 {
		t.Errorf("%d pane.process_info calls after the group changed once, want 2", n)
	}
	if want := []string{"-sh", "btop"}; len(changed) != 2 || changed[0] != want[0] || changed[1] != want[1] {
		t.Errorf("process_changed argv0s %v, want %v", changed, want)
	}
}

// A program that replaces another in the same process group, as exec does,
// leaves the group as it was: the bridge reads every pane all the same each
// ForegroundFullEvery.
func TestForegroundFullSweep(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{{"pid": 101, "name": "bash", "argv": []string{"/bin/bash"}, "cwd": "/tmp"}},
		}}
	})
	groups := &groupStandIn{groups: map[int]int{100: 101}}
	b, conn := newRexBridge(t, f)
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 10 * time.Millisecond
	b.ForegroundFullEvery = 100 * time.Millisecond
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
	groups.waitReads(t, 3)

	f.edit(func(s *fakeState) {
		s.procs["w1:p1"]["foreground_processes"] = []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}}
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
			t.Fatal("no process_changed for btop in the same group")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A shell gives the terminal to a new process group between its fork and
// the child's exec: Herdr, asked then, still names the shell. The bridge
// asks again on the next sweep, and so reports the program that exec
// started.
func TestForegroundGroupBeforeExec(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "sh", "argv": []string{"-sh"}, "cwd": "/tmp"}},
		}}
	})
	groups := &groupStandIn{groups: map[int]int{100: 100}}
	b, conn := newRexBridge(t, f)
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 10 * time.Millisecond
	b.ForegroundFullEvery = time.Hour
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
	groups.waitReads(t, 5)

	// The first ask in group 101 finds the forked shell, before its exec;
	// btop runs from the next.
	forked := false
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method != "pane.process_info" || groups.get(100) != 101 {
				return ""
			}
			if forked {
				s.procs["w1:p1"] = map[string]any{
					"shell_pid": 100, "foreground_process_group_id": 101,
					"foreground_processes": []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}},
				}
			}
			forked = true
			return ""
		}
	})
	groups.set(100, 101)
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
			t.Fatal("no process_changed for btop after the group changed before its exec")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// groupStandIn stands in for the foreground process group of the terminals
// of the fake's shells, which run no process: shell pid -> group.
type groupStandIn struct {
	mu     sync.Mutex
	groups map[int]int
	reads  int
}

func (g *groupStandIn) read(pid int) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	if group, ok := g.groups[pid]; ok {
		return group, nil
	}
	return 0, util.ErrNoForeground
}

func (g *groupStandIn) get(pid int) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.groups[pid]
}

func (g *groupStandIn) set(pid, group int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.groups[pid] = group
}

func (g *groupStandIn) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads
}

// waitReads waits until the bridge has read some shell's group n times.
func (g *groupStandIn) waitReads(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for g.count() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d group reads, want %d", g.count(), n)
		}
		time.Sleep(5 * time.Millisecond)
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
		app, eff := backend.Val(rec.App), backend.Val(rec.EffectiveApp)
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
	call(t, conn, "session.attach", backend.P{"session_id": sid}, nil)
	var p struct {
		Foreground map[string]any `json:"foreground"`
	}
	call(t, conn, "block.method", backend.P{"session_id": sid, "block_id": block, "method": "process"}, &p)
	if p.Foreground["argv0"] != "pi" || p.Foreground["name"] != "node" {
		t.Fatalf("foreground = %v, want argv0 pi name node", p.Foreground)
	}
}

// A status record names the foreground process the bridge last reported
// for the pane as its owner, as native Rex names the foreground when the
// report came.
func TestStatusRecordOwner(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 40, "foreground_process_group_id": 41,
			"foreground_processes": []map[string]any{{"pid": 41, "name": "2.1.353", "argv0": "claude", "cwd": "/tmp"}},
		}}
	})
	b, conn := newRexBridge(t, f)
	sid := b.IDs.Rex("session", "w1")
	call(t, conn, "session.attach", backend.P{"session_id": sid}, nil)
	f.edit(func(s *fakeState) { s.snap.Panes[0].TerminalTitle = "claude" }) // the bridge reads w1:p1's process
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *fakeState) {
		s.snap.Panes[0].AgentStatus, s.snap.Panes[0].Agent = "blocked", "claude"
		s.snap.Panes[1].AgentStatus, s.snap.Panes[1].Agent = "idle", "pi"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	owner := func(pane string) map[string]any {
		var r struct {
			Records []struct {
				Owner map[string]any `json:"owner"`
			} `json:"records"`
		}
		call(t, conn, "block.method", backend.P{"session_id": sid, "block_id": b.IDs.Rex("block", pane), "method": "program_status"}, &r)
		if len(r.Records) != 1 {
			t.Fatalf("%s: records = %+v, want one", pane, r.Records)
		}
		return r.Records[0].Owner
	}
	if o := owner("w1:p1"); o["pid"] != float64(41) || o["name"] != "2.1.353" {
		t.Fatalf("owner = %+v, want pid 41 name 2.1.353", o)
	}
	if o := owner("w1:p2"); o != nil {
		t.Errorf("owner of a pane with no process reported = %+v, want none", o)
	}
}

// process_changed names the foreground's executable and its ancestors up to
// the pane's shell, as native Rex sent btop's path, invoked_path and
// ancestors [zsh, login]; Herdr starts the shell itself, so its chain ends
// at the shell.
func TestProcessChangedPathAndAncestors(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.procs = map[string]map[string]any{"w1:p1": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "zsh", "argv": []string{"-zsh"}, "cwd": "/tmp"}},
		}}
	})
	groups := &groupStandIn{groups: map[int]int{100: 100}}
	b, conn := newRexBridge(t, f)
	b.Procs.Describe = func(pid int) (util.ProcessInfo, error) {
		switch pid {
		case 100:
			return util.ProcessInfo{PPID: 1, UID: 0, Name: "zsh", Path: "/bin/zsh", InvokedPath: "/bin/zsh"}, nil
		case 101:
			return util.ProcessInfo{PPID: 100, UID: 0, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.8/bin/btop", InvokedPath: "/opt/homebrew/bin/btop"}, nil
		}
		return util.ProcessInfo{}, util.ErrNoForeground
	}
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 20 * time.Millisecond
	go b.WatchForegrounds(t.Context())
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
	f.edit(func(s *fakeState) {
		s.procs["w1:p1"] = map[string]any{
			"shell_pid": 100, "foreground_process_group_id": 101,
			"foreground_processes": []map[string]any{{"pid": 101, "name": "btop", "argv": []string{"btop"}, "cwd": "/tmp"}},
		}
	})
	groups.set(100, 101)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, e := range drain(t, conn) {
			var p struct {
				Foreground struct {
					Name        string `json:"name"`
					Path        string `json:"path"`
					InvokedPath string `json:"invoked_path"`
				} `json:"foreground"`
				Ancestors []struct {
					PID  int    `json:"pid"`
					Name string `json:"name"`
					Path string `json:"path"`
				} `json:"ancestors"`
			}
			if e.Name != "block_event/process_changed" || json.Unmarshal(e.Payload, &p) != nil || p.Foreground.Name != "btop" {
				continue
			}
			if p.Foreground.Path != "/opt/homebrew/Cellar/btop/1.4.8/bin/btop" || p.Foreground.InvokedPath != "/opt/homebrew/bin/btop" ||
				len(p.Ancestors) != 1 || p.Ancestors[0].PID != 100 || p.Ancestors[0].Name != "zsh" || p.Ancestors[0].Path != "/bin/zsh" {
				t.Fatalf("process_changed = %s", e.Payload)
			}
			return
		}
	}
	t.Fatal("no process_changed for btop")
}
