package hc

import (
	"testing"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

// A tab label falls back to the terminal title before the foreground process
// name, as block labels do: Claude Code's process name is its version.
func TestWindowDisplayLabelPrefersTitleOverProcessName(t *testing.T) {
	term := hcctl.Terminal{
		Address: "t1", ID: "t1", Title: "Claude Code",
		Foreground: &hcctl.Foreground{PID: 41, Name: "2.1.352", Argv: []string{"claude"}},
	}
	if got := windowDisplayLabel(nil, term); got != "Claude Code" {
		t.Fatalf("windowDisplayLabel = %q, want Claude Code", got)
	}
	term.Name = "api"
	if got := windowDisplayLabel(nil, term); got != "api" {
		t.Fatalf("windowDisplayLabel with name = %q, want api", got)
	}
	term.Name, term.Title = "", ""
	if got := windowDisplayLabel(nil, term); got != "2.1.352" {
		t.Fatalf("windowDisplayLabel without title = %q, want 2.1.352", got)
	}
}
