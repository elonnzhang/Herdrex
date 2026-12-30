package herdr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

func viewerDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "v")
}

func viewerTokens(name string) map[string]string {
	return map[string]string{tokenFlavor: rex.ViewerFlavor, tokenViewer: name}
}

// A viewer has no foreground process for Rex to follow: WatchForegrounds
// never asks Herdr about the viewer's pane, so no process_changed comes for
// it.
func TestHerdrViewerIsNotPolledForForeground(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.snap.Panes[0].Tokens = viewerTokens("aaaaaaaaaaaa")
		s.procs = map[string]map[string]any{"w1:p2": {
			"shell_pid": 100, "foreground_process_group_id": 100,
			"foreground_processes": []map[string]any{{"pid": 100, "name": "sh", "argv": []string{"-sh"}, "cwd": "/tmp"}},
		}}
	})
	b := registered(f.api)
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	b.ViewerDir = viewerDir(t)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	conn, _ := rexTestClient(t, b)
	call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
	groups := &groupStandIn{groups: map[int]int{100: 100}}
	b.ForegroundGroup = groups.read
	b.ForegroundEvery = 10 * time.Millisecond
	b.ForegroundFullEvery = time.Hour
	go b.WatchForegrounds(t.Context())

	// Wait until the shell pane was asked for its process twice; the viewer
	// pane would have been asked before it in each sweep.
	deadline := time.Now().Add(5 * time.Second)
	var ids []string
	for {
		var shells int
		f.edit(func(s *fakeState) {
			ids = slices.Clone(s.procIDs)
			shells = 0
			for _, id := range ids {
				if id == "w1:p2" {
					shells++
				}
			}
		})
		if shells >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the shell pane was asked %d times, want 2; ids %v", shells, ids)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if slices.Contains(ids, "w1:p1") {
		t.Fatalf("WatchForegrounds asked about the viewer pane: %v", ids)
	}
	drain(t, conn)
}

// A viewer is not an agent: its Herdr agent status and title changes send no
// program_status_changed or desktop_notification, and its title change reads
// no process.
func TestHerdrViewerReportsNoStatusOrNotification(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.snap.Panes[0].Tokens = viewerTokens("aaaaaaaaaaaa")
	})
	b := registered(f.api)
	b.Notify = true
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	b.ViewerDir = viewerDir(t)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	conn, _ := rexTestClient(t, b)
	call(t, conn, "session.attach_all", backend.P{"event_scope": "all"}, nil)
	drain(t, conn)

	f.edit(func(s *fakeState) {
		p := &s.snap.Panes[0]
		p.AgentStatus, p.Agent = "blocked", "claude-code"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, e := range drain(t, conn) {
		if e.Name == "block_event/program_status_changed" || e.Name == "block_event/desktop_notification" {
			t.Errorf("the viewer got %s: %s", e.Name, e.Payload)
		}
	}

	f.edit(func(s *fakeState) {
		s.snap.Panes[0].TerminalTitle = "x.json"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *fakeState) {
		if len(s.procIDs) != 0 {
			t.Errorf("a viewer title change read processes %v", s.procIDs)
		}
	})
	drain(t, conn)
}

// block_creator.list works for a caller without a client, such as an
// internal probe.
func TestHerdrBlockCreatorListNilClient(t *testing.T) {
	r := newViewerRig(t, false)
	res, err := r.b.BlockCreatorList(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Creators) != 2 || res.Creators[1].Name != rex.ViewerCreator || len(res.Creators[1].API.Keys) != 45 {
		t.Fatalf("BlockCreatorList(nil) = %+v, want the terminal and the viewer with its keys", res.Creators)
	}
}

// session.open_items moves focus to the viewer it opens, and the move is in
// the caller's focus history: reverse goes back to the opener.
func TestOpenItemsRecordsFocusHistoryOnHerdr(t *testing.T) {
	r := newViewerRig(t, true)
	call(t, r.conn, "session.attach", map[string]any{"session_id": r.sid}, nil)
	if _, err := r.openItems(t); err != nil {
		t.Fatal(err)
	}
	var view api.View
	call(t, r.conn, "session.view", map[string]any{"session_id": r.sid}, &view)
	if got := backend.Val(view.Windows[0].FocusedBlockID); got == r.shell || got == "" {
		t.Fatalf("focused = %q after open_items, want the viewer", got)
	}
	var back reversed
	call(t, r.conn, "focus_history.reverse", map[string]any{"session_id": r.sid}, &back)
	if !back.Reversed || back.BlockID != r.shell {
		t.Fatalf("focus_history.reverse = %+v, want the opener %s", back, r.shell)
	}
}

// A viewer pane keeps its session across unchanged refreshes, and turning
// viewers off turns the block back into a shell.
func TestRefreshReusesViewerSessions(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.snap.Panes[0].Tokens = viewerTokens("aaaaaaaaaaaa")
	})
	b := registered(f.api)
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	b.ViewerDir = viewerDir(t)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid := b.IDs.Rex("session", "w1")
	old := b.reusable
	if old == nil {
		t.Fatal("no model after initial refresh")
	}
	if k := old.Session(sid).Windows[0].Blocks[0].Kind; k.Creator != rex.ViewerCreator {
		t.Fatalf("block kind = %+v, want a viewer", k)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.reusable != old {
		t.Fatal("unchanged viewer session was rebuilt")
	}
	b.ViewerProgram = nil
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.reusable == old {
		t.Fatal("turning viewers off kept the viewer model")
	}
	if k := b.reusable.Session(sid).Windows[0].Blocks[0].Kind; k.Creator != "" {
		t.Fatalf("block kind after turning viewers off = %+v, want the zero shell kind", k)
	}
	shell := b.reusable
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.reusable != shell {
		t.Fatal("unchanged shell session was rebuilt")
	}
}

// session.open_items leaves the viewer its items' names and detected types
// beside the control socket: the shown item's type comes from its name, and
// the caller's mime never counts.
func TestOpenItemsLeavesManifestOnHerdr(t *testing.T) {
	r := newViewerRig(t, true)
	a, csv := filepath.Join(r.dir, "a.txt"), filepath.Join(r.dir, "t.csv")
	var res api.SessionOpenItemsResult
	err := r.conn.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": r.sid, "opener": r.shell, "index": 1,
		"items": []map[string]any{
			{"kind": "file", "path": a, "name": "x.json", "mime": "application/pdf"},
			{"kind": "file", "path": csv, "mime": "application/pdf"},
		},
	}, &res)
	if err != nil {
		t.Fatal(err)
	}
	if res.Mime != "text/csv" {
		t.Fatalf("open_items mime = %q, want text/csv", res.Mime)
	}
	var applies []map[string]any
	r.f.edit(func(s *fakeState) { applies = slices.Clone(s.applies) })
	if len(applies) != 1 {
		t.Fatalf("layout.apply calls = %d, want 1", len(applies))
	}
	var argv []string
	for _, a := range applies[0]["root"].(map[string]any)["command"].([]any) {
		argv = append(argv, a.(string))
	}
	i := slices.Index(argv, "--control")
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("layout.apply command = %q, want --control", argv)
	}
	data, err := os.ReadFile(backend.OpenItemsFile(argv[i+1]))
	if err != nil {
		t.Fatal(err)
	}
	var got backend.ViewerManifest
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := []viewer.Item{
		{Kind: "file", Name: "x.json", Path: a},
		{Kind: "file", Path: csv, Mime: "text/csv"},
	}
	if got.Index != 1 || !slices.Equal(got.Items, want) {
		t.Errorf("items file = %+v, want index 1 and %+v", got, want)
	}
}
