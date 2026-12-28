package tmux

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func viewerTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "v")
}

// fakeViewerSession adds a session with a shell and a viewer pane to a fake
// tmux server, and a fixture whose backend knows the viewer folder.
func fakeViewerSession(t *testing.T) (*fixture, *tmuxctl.FakeServer, tmuxctl.SpawnResult, string) {
	t.Helper()
	fake := tmuxctl.NewFakeServer()
	ctx := t.Context()
	main, err := fake.NewSession(ctx, tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetPaneProcess(main.PaneID, 100, "zsh")
	vdir := viewerTestDir(t)
	sock := filepath.Join(vdir, "aaaaaaaaaaaa.sock")
	viewerPane, err := fake.SplitWindow(ctx, tmuxctl.SpawnParams{
		TargetPane: main.PaneID, CWD: "/tmp", Argv: []string{"herdrex", "view", "--control", sock},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetPaneProcess(viewerPane.PaneID, 200, "herdrex")
	f := newFixture(t, fake, "fake")
	f.b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	f.b.ViewerDir = vdir
	if err := f.b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	return f, fake, main, viewerPane.PaneID
}

// A viewer has no foreground process for Rex to follow: WatchForegrounds
// never asks about the viewer's pane.
func TestTmuxViewerIsNotPolledForForeground(t *testing.T) {
	f, fake, main, viewer := fakeViewerSession(t)
	f.b.ForegroundEvery = 10 * time.Millisecond
	f.b.ForegroundFullEvery = time.Hour
	go f.b.WatchForegrounds(t.Context())
	sid := f.b.IDs.Rex("session", main.SessionID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	waitReads(t, fake, 1)
	viewerTTY := "/dev/ttys" + strings.TrimPrefix(viewer, "%")
	reads := fake.ForegroundReads()
	shellTTY := "/dev/ttys" + strings.TrimPrefix(main.PaneID, "%")
	if len(reads) != 1 || !slices.Equal(reads[0], []string{shellTTY}) {
		t.Fatalf("Foregrounds read %v, want only the shell's terminal %s", reads, shellTTY)
	}
	for i, read := range reads {
		if slices.Contains(read, viewerTTY) {
			t.Errorf("Foregrounds call %d read the viewer terminal: %v", i, read)
		}
	}
}

// A viewer is not an agent: its OSC 7501 reports send no status change and
// no desktop notification.
func TestTmuxViewerReportsNoStatusOrNotification(t *testing.T) {
	f, _, main, viewer := fakeViewerSession(t)
	f.b.Notify = true
	sid := f.b.IDs.Rex("session", main.SessionID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	f.b.paneStatus(viewer, "state=blocked:app=claude-code")
	f.b.paneStatus(main.PaneID, "state=idle:app=pi")
	f.ev.wait(t, "block_event/program_status_changed", `"state":"idle"`)
	if n := f.ev.count("block_event/program_status_changed", `"blocked"`); n != 0 {
		t.Errorf("the viewer sent %d program_status_changed events", n)
	}
	if n := f.ev.count("block_event/desktop_notification", ""); n != 0 {
		t.Errorf("the viewer sent %d desktop notifications", n)
	}
	f.b.mu.Lock()
	_, has := f.b.statuses[viewer]
	f.b.mu.Unlock()
	if has {
		t.Error("the viewer's status was kept")
	}
}

// block_creator.list works without a client, and session.new_block answers
// a viewer flavor as herdr and hc do.
func TestTmuxBlockCreatorListAndSessionNewBlock(t *testing.T) {
	f := newViewerFixture(t)
	res, err := f.b.BlockCreatorList(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Creators) != 2 || res.Creators[1].Name != rex.ViewerCreator || len(res.Creators[1].API.Keys) != 45 {
		t.Fatalf("BlockCreatorList(nil) = %+v, want the terminal and the viewer with its keys", res.Creators)
	}
	if err := f.call(t, "session.new_block", map[string]any{"session_id": f.sid, "flavor": rex.ViewerFlavor}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Errorf("session.new_block(viewer) = %v, want not_supported", err)
	}
	if err := f.call(t, "session.new_block", map[string]any{"session_id": f.sid, "flavor": ""}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Errorf("session.new_block(empty) = %v, want bad_request", err)
	}
	if err := f.call(t, "session.new_block", map[string]any{"session_id": f.sid, "flavor": "com.example.unknown"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Errorf("session.new_block(unknown) = %v, want not_found", err)
	}
}

// session.open_items moves focus to the viewer it opens, and the move joins
// the caller's focus history: reverse focuses the opener again.
func TestOpenItemsRecordsFocusHistoryOnTmux(t *testing.T) {
	f := newViewerFixture(t)
	var res api.SessionOpenItemsResult
	f.must(t, "session.open_items", map[string]any{"session_id": f.sid, "opener": f.shell, "items": []map[string]any{
		{"kind": "file", "path": filepath.Join(f.dir, "a.txt")},
	}}, &res)
	viewer := backend.Val(res.BlockID)
	if viewer == "" {
		t.Fatal("session.open_items made no block")
	}
	v := f.view(t, f.sid)
	if got := backend.Val(v.Windows[0].FocusedBlockID); got != viewer {
		t.Fatalf("focused = %q after open_items, want the viewer %s", got, viewer)
	}
	var back struct {
		Reversed bool   `json:"reversed"`
		BlockID  string `json:"block_id"`
	}
	f.must(t, "focus_history.reverse", map[string]any{"session_id": f.sid}, &back)
	if !back.Reversed || back.BlockID != f.shell {
		t.Fatalf("focus_history.reverse = %+v, want the opener %s", back, f.shell)
	}
}
