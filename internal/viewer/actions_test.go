package viewer

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShortcutsByState(t *testing.T) {
	d := stamped(t)

	for _, tc := range []struct {
		name      string
		viewer    *Viewer
		wantCount int
		mustHave  []string
		mustLack  []string
	}{
		{
			name:      "text",
			viewer:    open(t, d, "a.txt"),
			wantCount: 20,
			mustHave:  []string{"next_view", "toggle_hex", "toggle_wrap", "toggle_line_numbers", "scroll_left", "close", "shortcuts"},
			mustLack:  []string{"toggle_header", "toggle_navigator", "select_next", "filter", "clear_filter", "open_entry", "go_parent"},
		},
		{
			name:      "csv",
			viewer:    open(t, d, "t.csv"),
			wantCount: 19,
			mustHave:  []string{"toggle_header", "toggle_hex", "show_view"},
			mustLack:  []string{"toggle_wrap", "toggle_line_numbers"},
		},
		{
			name:      "json",
			viewer:    open(t, d, "d.json"),
			wantCount: 20,
			mustHave:  []string{"toggle_wrap", "toggle_line_numbers", "toggle_hex"},
			mustLack:  []string{"toggle_header"},
		},
		{
			name:      "bin",
			viewer:    open(t, d, "bin.dat"),
			wantCount: 18,
			mustHave:  []string{"toggle_hex", "toggle_inspector"},
			mustLack:  []string{"toggle_wrap", "toggle_line_numbers", "toggle_header"},
		},
		{
			name:      "folder",
			viewer:    open(t, d, "dir"),
			wantCount: 24,
			mustHave:  []string{"select_next", "toggle_navigator", "filter", "open_entry"},
			mustLack:  []string{"toggle_hex", "go_parent", "clear_filter"},
		},
		{
			name:      "archive",
			viewer:    open(t, d, "arc.tar.gz"),
			wantCount: 25,
			mustHave:  []string{"select_next", "toggle_navigator", "filter", "open_entry", "toggle_hex"},
			mustLack:  []string{"go_parent", "clear_filter"},
		},
		{
			name:      "multi",
			viewer:    New([]Item{{Kind: "file", Path: d + "/a.txt"}, {Kind: "file", Path: d + "/t.csv"}}, 0),
			wantCount: 26,
			mustHave:  []string{"select_next", "toggle_navigator", "filter", "toggle_hex", "toggle_wrap", "toggle_line_numbers"},
			mustLack:  []string{"open_entry", "go_parent", "clear_filter"},
		},
		{
			name:      "empty",
			viewer:    New(nil, 0),
			wantCount: 2,
			mustHave:  []string{"close", "shortcuts"},
			mustLack:  []string{"scroll_down", "show_view", "reload"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acts := tc.viewer.Shortcuts()
			if len(acts) != tc.wantCount {
				var names []string
				for _, a := range acts {
					names = append(names, a.Method)
				}
				t.Fatalf("shortcuts count = %d (%q), want %d", len(acts), names, tc.wantCount)
			}
			have := map[string]bool{}
			for _, a := range acts {
				have[a.Method] = true
			}
			for _, m := range tc.mustHave {
				if !have[m] {
					t.Errorf("missing expected shortcut %q", m)
				}
			}
			for _, m := range tc.mustLack {
				if have[m] {
					t.Errorf("unexpected shortcut %q", m)
				}
			}
		})
	}
}

func TestDoViewScrollAndToggle(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b, "line %02d %sEND\n", i, strings.Repeat("a", 100))
	}
	p := filepath.Join(dir, "wide.txt")
	os.WriteFile(p, []byte(b.String()), 0o644)

	v := New([]Item{{Kind: "file", Path: p}}, 0)
	_ = screen(v, 80, 14) // sets width=80, height=12

	// Half-page and horizontal scroll.
	if _, _, err := v.Do("half_page_down", nil); err != nil {
		t.Fatal(err)
	}
	if got := screen(v, 80, 14)[0]; !strings.HasSuffix(got, "text  7-18/60") {
		t.Fatalf("after half_page_down header = %q", got)
	}
	if _, _, err := v.Do("scroll_right", nil); err != nil {
		t.Fatal(err)
	}
	if got := screen(v, 80, 14)[1]; strings.Contains(got, "line 07") {
		t.Fatalf("after scroll_right expected scrolled line, got %q", got)
	}
	if _, _, err := v.Do("scroll_left", nil); err != nil {
		t.Fatal(err)
	}
	if got := screen(v, 80, 14)[1]; !strings.Contains(got, "line 07") {
		t.Fatalf("after scroll_left expected start of line, got %q", got)
	}

	// toggle_hex switches to hex and back to previous view (json -> hex -> json).
	d := stamped(t)
	jv := open(t, d, "d.json")
	if _, _, err := jv.Do("toggle_hex", nil); err != nil {
		t.Fatal(err)
	}
	if got := screen(jv, 80, 14)[0]; !strings.Contains(got, "hex  ") {
		t.Fatalf("after toggle_hex header = %q", got)
	}
	if _, _, err := jv.Do("toggle_hex", nil); err != nil {
		t.Fatal(err)
	}
	if got := screen(jv, 80, 14)[0]; !strings.Contains(got, "json  ") {
		t.Fatalf("after second toggle_hex header = %q, want json", got)
	}

	// show_view("info") works even on files whose tab cycle omits info.
	if _, _, err := jv.Do("show_view", json.RawMessage(`{"view":"info"}`)); err != nil {
		t.Fatal(err)
	}
	if got := screen(jv, 80, 14)[0]; !strings.HasSuffix(got, "info") {
		t.Fatalf("after show_view(info) header = %q", got)
	}
	if got := len(jv.Shortcuts()); got != 18 {
		t.Fatalf("info view shortcuts = %d, want 18", got)
	}
}

func TestDoFolderNavigationAndErrors(t *testing.T) {
	d := stamped(t)
	v := open(t, d, "dir")

	// select_previous at start fails with preview.4's message.
	_, _, err := v.Do("select_previous", nil)
	var cf *ErrConflict
	if !errors.As(err, &cf) || cf.Reason != "This is the first item." {
		t.Fatalf("select_previous at start = %v", err)
	}

	// toggle_navigator hides and restores the list column.
	if _, _, err := v.Do("toggle_navigator", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(screen(v, 90, 14)[1], "│") {
		t.Fatal("toggle_navigator did not hide folder list")
	}
	if _, _, err := v.Do("toggle_navigator", nil); err != nil {
		t.Fatal(err)
	}

	// select_last then select_next fails with "This is the last item."
	if _, _, err := v.Do("select_last", nil); err != nil {
		t.Fatal(err)
	}
	_, _, err = v.Do("select_next", nil)
	if !errors.As(err, &cf) || cf.Reason != "This is the last item." {
		t.Fatalf("select_next at last = %v", err)
	}

	// Filter adds clear_filter to shortcuts; escape clears filter instead of closing.
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"one"}`)); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(v.Shortcuts(), func(a ShortcutAction) bool { return a.Method == "clear_filter" }) {
		t.Fatal("clear_filter missing from shortcuts while filtered")
	}
	if v.Key("escape") {
		t.Fatal("escape closed viewer while filter was active")
	}
	if slices.ContainsFunc(v.Shortcuts(), func(a ShortcutAction) bool { return a.Method == "clear_filter" }) {
		t.Fatal("clear_filter still present after escape cleared filter")
	}

	// ? opens and closes the shortcuts overlay.
	if v.Key("?") {
		t.Fatal("? closed viewer")
	}
	if got := screen(v, 90, 14)[0]; !strings.HasPrefix(got, "Keyboard Shortcuts") {
		t.Fatalf("? screen header = %q", got)
	}
	if v.Key("escape") {
		t.Fatal("escape closed viewer instead of closing shortcuts overlay")
	}
}
