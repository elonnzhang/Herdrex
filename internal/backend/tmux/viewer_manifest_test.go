package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex/api"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// failSplitWindowDriver fails every split, as tmux does when a window has no
// room for a new pane.
type failSplitWindowDriver struct {
	tmuxctl.Driver
}

func (d *failSplitWindowDriver) SplitWindow(context.Context, tmuxctl.SpawnParams) (tmuxctl.SpawnResult, error) {
	return tmuxctl.SpawnResult{}, errors.New("tmux split-window: no space for new pane")
}

// itemsFiles lists the items manifests left in dir.
func itemsFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".sock.items") {
			out = append(out, e.Name())
		}
	}
	return out
}

// When the viewer's split cannot be made after the items manifest was
// written beside its socket, no manifest is left behind.
func TestFailedViewerSplitOnTmuxLeavesNoItemsFile(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	a, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, &failSplitWindowDriver{Driver: fake}, "fake")
	f.b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	f.b.ViewerDir = filepath.Join(vdir, "v")
	if err := f.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := f.b.IDs.Rex("session", a.SessionID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	file := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var res api.SessionOpenItemsResult
	err = f.call(t, "session.open_items", map[string]any{
		"session_id": sid, "opener": f.b.IDs.Rex("block", a.PaneID),
		"items": []map[string]any{{"kind": "file", "path": file}},
	}, &res)
	if err == nil {
		t.Fatal("session.open_items with a failing split succeeded")
	}
	if got := itemsFiles(t, f.b.ViewerDir); len(got) != 0 {
		t.Errorf("items manifests left after the failed split: %v", got)
	}
}
