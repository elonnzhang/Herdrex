package tmux

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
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

	// Claude Code's process name is its version.
	fake.SetForeground(main.PaneID, tmuxctl.Foreground{PID: 51543, Name: "2.1.353", Argv0: "claude"})
	p := process()
	if p.Foreground == nil || p.Foreground.PID != 51543 || p.Foreground.Name != "2.1.353" || val(p.Foreground.Argv0) != "claude" {
		t.Fatalf("process foreground = %+v, want pid 51543 name 2.1.353 argv0 claude", p.Foreground)
	}
	waitForeground(t, f, "claude")

	// mo status is a bash script: the name stays bash and only argv0 tells it
	// from the shell.
	fake.SetForeground(main.PaneID, tmuxctl.Foreground{PID: 51940, Name: "bash", Argv0: "/bin/bash"})
	waitForeground(t, f, "/bin/bash")

	// Without ps the pane's own process stands in, without an argv0.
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
