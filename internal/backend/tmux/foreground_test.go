package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// The foreground of a pane is the process ps finds in the foreground of its
// terminal, with its argv0, as native Rex reports it: tmux's
// pane_current_command is only the process name, and pane_pid the shell's.
func TestForegroundFromTerminal(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	main, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	// The shell tmux started, which pane_pid and pane_current_command name.
	fake.SetPaneProcess(main.PaneID, 51540, "zsh")
	f := newFixture(t, fake, "fake")
	f.b.ForegroundEvery = 20 * time.Millisecond
	f.b.ForegroundFullEvery = 20 * time.Millisecond
	go f.b.WatchForegrounds(t.Context())
	sid := f.b.IDs.Rex("session", main.SessionID)
	bid := f.b.IDs.Rex("block", main.PaneID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)

	process := func() backend.TerminalProcessResult {
		t.Helper()
		var p backend.TerminalProcessResult
		f.must(t, "block.method", map[string]any{"session_id": sid, "block_id": bid, "method": "process"}, &p)
		return p
	}

	// Claude Code's process name is its version, which tmux names the pane's
	// command by.
	fake.SetForeground(main.PaneID, tmuxctl.Foreground{PID: 51543, Name: "2.1.353", Argv0: "claude"})
	fake.SetPaneProcess(main.PaneID, 51540, "2.1.353")
	p := process()
	if p.Foreground == nil || p.Foreground.PID != 51543 || p.Foreground.Name != "2.1.353" || backend.Val(p.Foreground.Argv0) != "claude" {
		t.Fatalf("process foreground = %+v, want pid 51543 name 2.1.353 argv0 claude", p.Foreground)
	}
	waitForeground(t, f, "claude")

	// mo status is a bash script: the name stays bash and only argv0 tells it
	// from the shell.
	fake.SetForeground(main.PaneID, tmuxctl.Foreground{PID: 51940, Name: "bash", Argv0: "/bin/bash"})
	fake.SetPaneProcess(main.PaneID, 51540, "bash")
	waitForeground(t, f, "/bin/bash")

	// Without ps the pane's own process stands in, without an argv0.
	fake.SetPaneProcess(main.PaneID, 51540, "zsh")
	fake.SetForegroundsError(errors.New("ps: not found"))
	p = process()
	if p.Foreground == nil || p.Foreground.PID != 51540 || p.Foreground.Name != "zsh" || p.Foreground.Argv0 != nil {
		t.Fatalf("process foreground without ps = %+v, want pid 51540 name zsh and no argv0", p.Foreground)
	}
}

// waitForeground waits for a process_changed whose foreground has the
// argv0. The fixture's session has the one block.
func waitForeground(t *testing.T, f *fixture, argv0 string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.ev.mu.Lock()
		for _, s := range f.ev.list {
			var p struct {
				Foreground map[string]any `json:"foreground"`
			}
			if s.name == "block_event/process_changed" && json.Unmarshal(s.payload, &p) == nil && p.Foreground["argv0"] == argv0 {
				f.ev.mu.Unlock()
				return
			}
		}
		f.ev.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no process_changed with argv0 %q", argv0)
}

// ps runs only for the terminals of attached sessions' panes, and only when
// it can find something new: once for each pane at first, then for a pane
// whose process tmux names differently, and for all of them every
// ForegroundFullEvery. With no client attached it does not run.
func TestForegroundReadsAreFew(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "a", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "b", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetPaneProcess(a.PaneID, 100, "zsh")
	fake.SetPaneProcess(other.PaneID, 200, "zsh")
	f := newFixture(t, fake, "fake")
	f.b.ForegroundEvery = 10 * time.Millisecond
	f.b.ForegroundFullEvery = time.Hour
	go f.b.WatchForegrounds(t.Context())

	time.Sleep(100 * time.Millisecond)
	if n := len(fake.ForegroundReads()); n != 0 {
		t.Fatalf("%d ps runs with no client attached, want none", n)
	}

	f.must(t, "session.attach", map[string]any{"session_id": f.b.IDs.Rex("session", a.SessionID)}, nil)
	waitReads(t, fake, 1)
	time.Sleep(100 * time.Millisecond)
	reads := fake.ForegroundReads()
	if len(reads) != 1 || !slices.Equal(reads[0], []string{"/dev/ttys" + a.PaneID[1:]}) {
		t.Fatalf("ps runs %v, want one for the attached pane's terminal alone", reads)
	}

	// tmux names a new program: its terminal is read again.
	fake.SetPaneProcess(a.PaneID, 100, "btop")
	waitReads(t, fake, 2)
	if got := fake.ForegroundReads()[1]; !slices.Equal(got, []string{"/dev/ttys" + a.PaneID[1:]}) {
		t.Fatalf("ps run after the program changed read %v", got)
	}
}

func waitReads(t *testing.T, fake *tmuxctl.FakeServer, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.ForegroundReads()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("ps ran %d times, want %d", len(fake.ForegroundReads()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A tmux server on this machine has its panes' foreground read in-process,
// from each pane_pid, so it needs no ps: with sh and ps failing, the
// foreground still has its argv0.
func TestForegroundWithoutPS(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	srv, err := tmuxctl.StartIsolatedServer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	f := newFixture(t, tmuxctl.NewCLIDriver(srv.Target), srv.Target.Label())
	var created backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{"label": "fg", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{
		"flavor": rex.ShellFlavor, "options": map[string]any{"cwd": "/tmp", "command": []string{"sleep", "600"}},
	}}}}}, &created)
	sid, bid := created.SessionID, created.InitialWindows[0].BlockIDs[0]

	bin := t.TempDir()
	for _, name := range []string{"sh", "ps"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var p backend.TerminalProcessResult
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		f.must(t, "block.method", map[string]any{"session_id": sid, "block_id": bid, "method": "process"}, &p)
		if p.Foreground != nil && backend.Val(p.Foreground.Argv0) == "sleep" {
			break
		}
	}
	if p.Foreground == nil || p.Foreground.Name != "sleep" || backend.Val(p.Foreground.Argv0) != "sleep" {
		t.Fatalf("process foreground = %+v, want name sleep argv0 sleep", p.Foreground)
	}
}

// A pane whose process tmux does not name yet has no foreground, as native
// Rex's first process_changed for a new block is {"generation":1,
// "foreground":null}, not a process with pid 0 and no name.
func TestForegroundUnknownPaneIsNull(t *testing.T) {
	b := New(tmuxctl.NewFakeServer(), "fake")
	t.Cleanup(b.Close)
	if fg, _ := b.foreground(b.foregroundOf("%9", tmuxctl.Pane{CurrentPath: "/tmp"}), tmuxctl.Pane{CurrentPath: "/tmp"}); fg != nil {
		t.Fatalf("foreground = %+v; want nil", *fg)
	}
	if fg, _ := b.foreground(b.foregroundOf("%9", tmuxctl.Pane{PID: 42, CurrentCommand: "zsh", CurrentPath: "/tmp"}), tmuxctl.Pane{CurrentPath: "/tmp"}); fg == nil || fg.PID != 42 || fg.Name != "zsh" {
		t.Fatalf("foreground = %+v; want pid 42 zsh", fg)
	}
}

// A local pane's foreground names its user, as native Rex's process_changed
// does ("user":"elon" next to "user_id":501); a remote one leaves it out.
func TestForegroundNamesLocalUser(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	b := New(tmuxctl.NewFakeServer(), "fake")
	t.Cleanup(b.Close)
	fg, _ := b.foreground(tmuxctl.Foreground{PID: 42, Name: "zsh"}, tmuxctl.Pane{CurrentPath: "/tmp"})
	if fg == nil || fg.User == nil || *fg.User != u.Username {
		t.Fatalf("foreground = %+v; want user %s", fg, u.Username)
	}
	b.Files = backend.LocalFiles{}
	if fg, _ := b.foreground(tmuxctl.Foreground{PID: 42, Name: "zsh"}, tmuxctl.Pane{CurrentPath: "/tmp"}); fg.User != nil {
		t.Fatalf("remote foreground user = %s; want none", *fg.User)
	}
}

// A local pane's foreground names its executable and its ancestors up to
// the pane's own process, as native Rex sent btop's path, invoked_path and
// ancestors; tmux starts the shell itself, so the chain ends at the shell.
func TestForegroundPathAndAncestors(t *testing.T) {
	b := New(&tmuxctl.CLIDriver{}, "local")
	t.Cleanup(b.Close)
	b.Procs.Describe = func(pid int) (util.ProcessInfo, error) {
		switch pid {
		case 100:
			return util.ProcessInfo{PPID: 1, UID: 501, Name: "zsh", Path: "/bin/zsh", InvokedPath: "/bin/zsh"}, nil
		case 101:
			return util.ProcessInfo{PPID: 100, UID: 501, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.8/bin/btop", InvokedPath: "/opt/homebrew/bin/btop"}, nil
		}
		return util.ProcessInfo{}, util.ErrNoForeground
	}
	pane := tmuxctl.Pane{PID: 100, CurrentCommand: "btop", CurrentPath: "/tmp"}
	fg, anc := b.foreground(tmuxctl.Foreground{PID: 101, Name: "btop"}, pane)
	if backend.Val(fg.Path) != "/opt/homebrew/Cellar/btop/1.4.8/bin/btop" || backend.Val(fg.InvokedPath) != "/opt/homebrew/bin/btop" {
		t.Fatalf("foreground = %+v", fg)
	}
	if len(anc) != 1 || anc[0].PID != 100 || anc[0].Name != "zsh" || backend.Val(anc[0].Path) != "/bin/zsh" {
		t.Fatalf("ancestors = %+v", anc)
	}
	// A remote tmux's processes are not this machine's.
	b.Files = backend.LocalFiles{}
	if fg, anc := b.foreground(tmuxctl.Foreground{PID: 101, Name: "btop"}, pane); fg.Path != nil || anc != nil {
		t.Fatalf("remote foreground = %+v, ancestors %+v", fg, anc)
	}
}
