package hc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// TestViewerActionsAll30 tests every one of the 30 viewer methods added in
// Rex 1.1.0-preview.4 end-to-end through the hc backend and a real
// viewer.Run program over the Unix control socket.
func TestViewerActionsAll30(t *testing.T) {
	r := newViewerRig(t)

	// Prepare fixtures covering text, csv, json, binary, folder, and multi-item.
	txtPath := filepath.Join(r.dir, "long.txt")
	os.WriteFile(txtPath, []byte("line 001 "+string(makeBytes('x', 120))+"\nline 002\nline 003\nline 004\nline 005\n"), 0o644)
	csvPath := filepath.Join(r.dir, "t.csv")
	os.WriteFile(csvPath, []byte("name,qty\napple,3\npear,5\n"), 0o644)
	folderPath := filepath.Join(r.dir, "dir")
	os.MkdirAll(filepath.Join(folderPath, "sub"), 0o755)
	os.WriteFile(filepath.Join(folderPath, "alpha.txt"), []byte("alpha\n"), 0o644)
	os.WriteFile(filepath.Join(folderPath, "beta.txt"), []byte("beta\n"), 0o644)

	startLiveViewer := func(t *testing.T, block string, items []viewer.Item) (<-chan struct{}, *error) {
		t.Helper()
		sock := r.terminalOf(t, block).Labels[labelControl]
		if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
			t.Fatal(err)
		}
		term := newFakeViewerTerm()
		stopped := make(chan struct{})
		var runErr error
		go func() {
			runErr = viewer.Run(t.Context(), term, items, 0, sock)
			close(stopped)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("viewer control socket %s did not appear", sock)
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Cleanup(func() {
			term.closeInput()
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
			}
		})
		return stopped, &runErr
	}

	bcall := func(block, method string, args map[string]any, out any) error {
		if args == nil {
			args = map[string]any{}
		}
		return r.rc.Call(t.Context(), "block.method", map[string]any{
			"session_id": r.sid,
			"block_id":   block,
			"method":     method,
			"args":       args,
		}, out)
	}

	// 1. Text file: shortcuts (20), view/scroll/toggle/reload/show_view/close.
	t.Run("text", func(t *testing.T) {
		v := r.split(t, txtPath)
		stopped, runErr := startLiveViewer(t, v, []viewer.Item{{Kind: "file", Path: txtPath}})

		var sc api.ViewerShortcutsResult
		if err := bcall(v, "shortcuts", nil, &sc); err != nil {
			t.Fatalf("shortcuts: %v", err)
		}
		if len(sc.Actions) != 20 {
			t.Fatalf("text shortcuts count = %d, want 20", len(sc.Actions))
		}
		for _, m := range []string{
			"scroll_down", "scroll_up", "scroll_left", "scroll_right",
			"half_page_down", "half_page_up", "page_down", "page_up",
			"scroll_to_top", "scroll_to_bottom",
			"toggle_wrap", "toggle_line_numbers", "toggle_inspector",
			"toggle_hex", "toggle_hex",
			"next_view", "previous_view", "reload",
		} {
			if err := bcall(v, m, nil, nil); err != nil {
				t.Errorf("%s on text: %v", m, err)
			}
		}
		if err := bcall(v, "show_view", map[string]any{"view": "hex"}, nil); err != nil {
			t.Errorf("show_view(hex): %v", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": "info"}, nil); err != nil {
			t.Errorf("show_view(info): %v", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": "table"}, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("show_view(table) on text = %v, want conflict", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": "bogus"}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("show_view(bogus) = %v, want bad_request", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": ""}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("show_view('') = %v, want bad_request", err)
		}
		for _, m := range []string{"toggle_header", "toggle_navigator", "select_next", "select_previous", "select_first", "select_last", "open_entry", "go_parent", "clear_filter"} {
			if err := bcall(v, m, nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
				t.Errorf("%s on text = %v, want conflict", m, err)
			}
		}
		if err := bcall(v, "filter", map[string]any{"text": "x"}, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("filter on text = %v, want conflict", err)
		}
		if err := bcall(v, "close", nil, nil); err != nil {
			t.Fatalf("close: %v", err)
		}
		select {
		case <-stopped:
			if *runErr != nil {
				t.Fatalf("viewer exited with error: %v", *runErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("close did not stop viewer.Run")
		}
	})

	// 2. CSV: toggle_header applies in table view; toggle_wrap conflicts.
	t.Run("csv", func(t *testing.T) {
		v := r.split(t, csvPath)
		startLiveViewer(t, v, []viewer.Item{{Kind: "file", Path: csvPath}})
		var sc api.ViewerShortcutsResult
		if err := bcall(v, "shortcuts", nil, &sc); err != nil {
			t.Fatalf("shortcuts: %v", err)
		}
		if len(sc.Actions) != 19 {
			t.Fatalf("csv shortcuts count = %d, want 19", len(sc.Actions))
		}
		if err := bcall(v, "toggle_header", nil, nil); err != nil {
			t.Errorf("toggle_header on csv: %v", err)
		}
		if err := bcall(v, "toggle_wrap", nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("toggle_wrap on csv table = %v, want conflict", err)
		}
	})

	// 3. Folder: list navigation, open_entry, go_parent, filter, clear_filter, toggle_navigator.
	t.Run("folder", func(t *testing.T) {
		v := r.split(t, folderPath)
		startLiveViewer(t, v, []viewer.Item{{Kind: "directory", Path: folderPath}})
		var sc api.ViewerShortcutsResult
		if err := bcall(v, "shortcuts", nil, &sc); err != nil {
			t.Fatalf("shortcuts: %v", err)
		}
		if len(sc.Actions) != 24 {
			t.Fatalf("folder shortcuts count = %d, want 24", len(sc.Actions))
		}
		if err := bcall(v, "select_previous", nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("select_previous at start = %v, want conflict", err)
		}
		for _, m := range []string{"select_next", "select_last", "select_first", "toggle_navigator", "toggle_navigator"} {
			if err := bcall(v, m, nil, nil); err != nil {
				t.Errorf("%s on folder: %v", m, err)
			}
		}
		if err := bcall(v, "go_parent", nil, nil); err != nil {
			t.Errorf("go_parent from selected entry: %v", err)
		}
		if err := bcall(v, "open_entry", nil, nil); err != nil {
			t.Errorf("open_entry from folder root: %v", err)
		}
		if err := bcall(v, "go_parent", nil, nil); err != nil {
			t.Errorf("go_parent after open_entry: %v", err)
		}
		if err := bcall(v, "filter", map[string]any{"text": ""}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("filter empty = %v, want bad_request", err)
		}
		if err := bcall(v, "filter", map[string]any{"text": "alp"}, nil); err != nil {
			t.Errorf("filter('alp'): %v", err)
		}
		if err := bcall(v, "clear_filter", nil, nil); err != nil {
			t.Errorf("clear_filter: %v", err)
		}
		if err := bcall(v, "clear_filter", nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("second clear_filter = %v, want conflict", err)
		}
	})

	// 4. Empty viewer: only close and shortcuts apply.
	t.Run("empty", func(t *testing.T) {
		v := r.split(t, "")
		startLiveViewer(t, v, nil)
		var sc api.ViewerShortcutsResult
		if err := bcall(v, "shortcuts", nil, &sc); err != nil {
			t.Fatalf("shortcuts: %v", err)
		}
		var names []string
		for _, a := range sc.Actions {
			names = append(names, a.Method)
		}
		if !slices.Equal(names, []string{"close", "shortcuts"}) {
			t.Fatalf("empty shortcuts = %q, want [close shortcuts]", names)
		}
		if err := bcall(v, "scroll_down", nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("scroll_down on empty = %v, want conflict", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": "text"}, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("show_view(text) on empty = %v, want conflict", err)
		}
		if err := bcall(v, "show_view", map[string]any{"view": "bogus"}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("show_view(bogus) on empty = %v, want bad_request", err)
		}
	})

	// 5. Viewer whose UI process is not running: validation still yields bad_request,
	// valid calls yield conflict.
	t.Run("ui_not_running", func(t *testing.T) {
		v := r.split(t, txtPath)
		if err := bcall(v, "show_view", map[string]any{"view": "bogus"}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("show_view(bogus) without UI = %v, want bad_request", err)
		}
		if err := bcall(v, "filter", map[string]any{"text": ""}, nil); !rex.IsErrorCode(err, rex.CodeBadRequest) {
			t.Errorf("filter('') without UI = %v, want bad_request", err)
		}
		if err := bcall(v, "scroll_down", nil, nil); !rex.IsErrorCode(err, rex.CodeConflict) {
			t.Errorf("scroll_down without UI = %v, want conflict", err)
		}
	})
}

func makeBytes(c byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return b
}

type fakeViewerTerm struct {
	r       *os.File
	w       *os.File
	resized chan os.Signal
}

func newFakeViewerTerm() *fakeViewerTerm {
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	return &fakeViewerTerm{r: r, w: w, resized: make(chan os.Signal, 1)}
}

func (f *fakeViewerTerm) Read(p []byte) (int, error)  { return f.r.Read(p) }
func (f *fakeViewerTerm) Write(p []byte) (int, error) { return len(p), nil }
func (f *fakeViewerTerm) Size() (int, int, error)     { return 90, 20, nil }
func (f *fakeViewerTerm) Resized() <-chan os.Signal   { return f.resized }
func (f *fakeViewerTerm) closeInput() {
	f.w.Close()
	f.r.Close()
}

var _ = json.RawMessage(nil)
