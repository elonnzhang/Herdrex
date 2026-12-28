package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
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

// manifestDriver writes the items manifest ViewerArgv leaves beside a
// viewer's control socket before tmux starts the pane, and can be told to
// fail a later split or new window.
type manifestDriver struct {
	tmuxctl.Driver
	dir             string
	mu              sync.Mutex
	splits          int
	windows         int
	failSplitAt     int
	failNewWindowAt int
	manifests       []string
}

// controlSocketIn is the viewer control socket in argv, or "" when the
// command is not a viewer's of dir.
func controlSocketIn(argv []string, dir string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if argv[i] == "--control" {
			sock := argv[i+1]
			if filepath.Dir(sock) == filepath.Clean(dir) && strings.HasSuffix(sock, ".sock") {
				return sock
			}
			return ""
		}
	}
	return ""
}

func (d *manifestDriver) writeManifest(p tmuxctl.SpawnParams) {
	sock := controlSocketIn(p.Argv, d.dir)
	if sock == "" {
		return
	}
	if err := os.WriteFile(backend.OpenItemsFile(sock), []byte(`{}`), 0o600); err == nil {
		d.mu.Lock()
		d.manifests = append(d.manifests, sock)
		d.mu.Unlock()
	}
}

func (d *manifestDriver) manifestSockets() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.manifests...)
}

func (d *manifestDriver) NewSession(ctx context.Context, p tmuxctl.SpawnParams) (tmuxctl.SpawnResult, error) {
	d.writeManifest(p)
	return d.Driver.NewSession(ctx, p)
}

func (d *manifestDriver) NewWindow(ctx context.Context, p tmuxctl.SpawnParams) (tmuxctl.SpawnResult, error) {
	d.writeManifest(p)
	d.mu.Lock()
	d.windows++
	n := d.windows
	d.mu.Unlock()
	if d.failNewWindowAt > 0 && n == d.failNewWindowAt {
		return tmuxctl.SpawnResult{}, errors.New("tmux new-window: failed")
	}
	return d.Driver.NewWindow(ctx, p)
}

func (d *manifestDriver) SplitWindow(ctx context.Context, p tmuxctl.SpawnParams) (tmuxctl.SpawnResult, error) {
	d.writeManifest(p)
	d.mu.Lock()
	d.splits++
	n := d.splits
	d.mu.Unlock()
	if d.failSplitAt > 0 && n == d.failSplitAt {
		return tmuxctl.SpawnResult{}, errors.New("tmux split-window: no space for new pane")
	}
	return d.Driver.SplitWindow(ctx, p)
}

func newManifestFixture(t *testing.T, configure func(*manifestDriver)) (*fixture, *manifestDriver, tmuxctl.SpawnResult) {
	t.Helper()
	fake := tmuxctl.NewFakeServer()
	main, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	d := &manifestDriver{Driver: fake, dir: filepath.Join(vdir, "v")}
	if configure != nil {
		configure(d)
	}
	f := newFixture(t, d, "fake")
	f.b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	f.b.ViewerDir = d.dir
	if err := f.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := f.b.IDs.Rex("session", main.SessionID)
	f.must(t, "session.attach", map[string]any{"session_id": sid}, nil)
	return f, d, main
}

func shellLayout() map[string]any {
	return map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}}
}

func viewerLayout() map[string]any {
	return map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor}}
}

func splitLayout(before, after map[string]any) map[string]any {
	return map[string]any{"split": map[string]any{
		"direction": "horizontal", "ratio": 0.5, "before": before, "after": after,
	}}
}

// A nested viewer is spawned before a later split of the same layout fails:
// the manifest written for it is removed with the window.
func TestFailedNestedViewerSplitInNewWindowLeavesNoItemsFile(t *testing.T) {
	f, d, main := newManifestFixture(t, func(d *manifestDriver) { d.failSplitAt = 3 })
	sid := f.b.IDs.Rex("session", main.SessionID)
	layout := splitLayout(
		splitLayout(shellLayout(), viewerLayout()),
		splitLayout(shellLayout(), shellLayout()),
	)
	err := f.call(t, "session.new_window", map[string]any{"session_id": sid, "layout": layout}, nil)
	if err == nil {
		t.Fatal("session.new_window with a failing split succeeded")
	}
	if got := d.manifestSockets(); len(got) != 1 {
		t.Fatalf("viewer manifests = %v, want the one nested viewer's", got)
	}
	if got := itemsFiles(t, f.b.ViewerDir); len(got) != 0 {
		t.Errorf("items manifests left after the failed layout: %v", got)
	}
}

// A nested viewer spec is made for a split that then fails: the manifest
// written for that viewer is removed.
func TestFailedNestedViewerSpecSplitLeavesNoItemsFile(t *testing.T) {
	f, d, main := newManifestFixture(t, func(d *manifestDriver) { d.failSplitAt = 3 })
	sid := f.b.IDs.Rex("session", main.SessionID)
	layout := splitLayout(
		splitLayout(shellLayout(), viewerLayout()),
		shellLayout(),
	)
	err := f.call(t, "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": f.b.IDs.Rex("block", main.PaneID),
		"direction": "horizontal", "side": "after", "layout": layout,
	}, nil)
	if err == nil {
		t.Fatal("session.new_split with a failing nested viewer split succeeded")
	}
	if got := d.manifestSockets(); len(got) != 1 {
		t.Fatalf("viewer manifests = %v, want the nested viewer spec's", got)
	}
	if got := itemsFiles(t, f.b.ViewerDir); len(got) != 0 {
		t.Errorf("items manifests left after the failed split: %v", got)
	}
}

// session.create rolls back after its first window spawned a nested viewer:
// the manifest written for that viewer is removed.
func TestNestedViewerRollbackOnSessionCreateLeavesNoItemsFile(t *testing.T) {
	f, d, _ := newManifestFixture(t, func(d *manifestDriver) { d.failNewWindowAt = 1 })
	var res api.SessionCreateResult
	err := f.call(t, "session.create", map[string]any{
		"label": "rollback",
		"initial_windows": []map[string]any{
			{"layout": splitLayout(shellLayout(), viewerLayout())},
			{"layout": shellLayout()},
		},
	}, &res)
	if err == nil {
		t.Fatal("session.create with a failing second window succeeded")
	}
	if got := d.manifestSockets(); len(got) != 1 {
		t.Fatalf("viewer manifests = %v, want the nested viewer's", got)
	}
	if got := itemsFiles(t, f.b.ViewerDir); len(got) != 0 {
		t.Errorf("items manifests left after the rollback: %v", got)
	}
}

// A nested viewer layout that succeeds keeps exactly the manifest beside its
// viewer's control socket.
func TestSuccessfulNestedViewerLayoutKeepsItemsFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(t *testing.T, f *fixture, main tmuxctl.SpawnResult)
	}{
		{"session.new_window", func(t *testing.T, f *fixture, main tmuxctl.SpawnResult) {
			sid := f.b.IDs.Rex("session", main.SessionID)
			var res api.SessionNewWindowResult
			f.must(t, "session.new_window", map[string]any{
				"session_id": sid, "layout": splitLayout(shellLayout(), viewerLayout()),
			}, &res)
		}},
		{"session.new_split", func(t *testing.T, f *fixture, main tmuxctl.SpawnResult) {
			sid := f.b.IDs.Rex("session", main.SessionID)
			var res api.SessionNewSplitResult
			f.must(t, "session.new_split", map[string]any{
				"session_id": sid, "anchor_id": f.b.IDs.Rex("block", main.PaneID),
				"direction": "horizontal", "side": "after",
				"layout": splitLayout(shellLayout(), viewerLayout()),
			}, &res)
		}},
		{"session.create", func(t *testing.T, f *fixture, _ tmuxctl.SpawnResult) {
			var res api.SessionCreateResult
			f.must(t, "session.create", map[string]any{
				"label": "nested",
				"initial_windows": []map[string]any{
					{"layout": splitLayout(shellLayout(), viewerLayout())},
				},
			}, &res)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d, main := newManifestFixture(t, nil)
			tc.call(t, f, main)
			socks := d.manifestSockets()
			if len(socks) != 1 {
				t.Fatalf("viewer spawns = %v, want one nested viewer", socks)
			}
			want := filepath.Base(backend.OpenItemsFile(socks[0]))
			if got := itemsFiles(t, f.b.ViewerDir); len(got) != 1 || got[0] != want {
				t.Errorf("items manifests = %v, want only %s", got, want)
			}
			if _, err := os.Stat(backend.OpenItemsFile(socks[0])); err != nil {
				t.Errorf("viewer manifest = %v", err)
			}
		})
	}
}
