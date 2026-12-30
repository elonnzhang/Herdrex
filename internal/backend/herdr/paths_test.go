package herdr

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

func TestControllingTerminalInput(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	c, sent := recordingTerminal(t)
	b.hubs["p"] = &hub{conn: c, control: true, size: term.Size{Cols: 90, Rows: 24}}
	block := b.IDs.Rex("block", "p")
	target := backend.BlockTarget{BlockID: block}
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, p map[string]any) string {
			t.Errorf("unexpected RPC %s with a controlling terminal", method)
			return "unexpected"
		}
	})
	size, err := b.BlockSize(t.Context(), target)
	if err != nil || size.Cols != 90 || size.Rows != 24 {
		t.Fatalf("size = %+v, %v", size, err)
	}
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "a"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{{1, 2, 'h', 'i'}, {1, 1, 'a'}} {
		select {
		case got := <-sent:
			if !bytes.Equal(got, want) {
				t.Fatalf("input = %x, want %x", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing input %x", want)
		}
	}
}

func TestSizeByBlockChecksOnlyItsLiveView(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	f.edit(func(s *fakeState) { s.addTab("w2", "w2:t2", "w2:p2") })
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	b.hubMu.Lock()
	b.hubs["w2:p1"] = &hub{control: true, size: term.Size{Cols: 120, Rows: 30}}
	b.hubMu.Unlock()
	var exports []string
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, p map[string]any) string {
			if method == "layout.export" {
				exports = append(exports, p["tab_id"].(string))
			}
			return ""
		}
	})
	p := backend.P{"block_id": b.IDs.Rex("block", "w2:p1")}
	var size backend.TerminalSizeResult
	call(t, conn, "com.superlogical.terminal.size", p, &size)
	if size.Columns != 120 || size.Rows != 30 {
		t.Fatalf("size = %+v, want 120x30", size)
	}
	f.edit(func(s *fakeState) {
		if !slices.Equal(exports, []string{"w2:t1"}) {
			t.Errorf("exported %v, want only w2:t1", exports)
		}
		// A pane can close while its tab and the hub are still here.
		s.layouts["w2:t1"] = row("other")
	})
	err := conn.Call(t.Context(), "com.superlogical.terminal.size", p, nil)
	if !rex.IsErrorCode(err, rex.CodeNotFound) {
		t.Fatalf("size after pane closed = %v, want not_found", err)
	}
	f.edit(func(s *fakeState) {
		delete(s.layouts, "w2:t1")
	})
	err = conn.Call(t.Context(), "com.superlogical.terminal.size", p, nil)
	if !rex.IsErrorCode(err, rex.CodeNotFound) {
		t.Fatalf("size after close = %v, want not_found", err)
	}
}

func TestDetachedSizeTracksLayoutChanges(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w", "one")
		s.addTab("w", "t", "a", "b")
		s.snap.Layouts[0].Panes[1].Rect.Width = 96
	})
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	p := backend.P{"block_id": b.IDs.Rex("block", "b")}
	reads := 0
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "session.snapshot" {
				reads++
			}
			return ""
		}
	})
	check := func(cols int64, snapshots int) {
		t.Helper()
		var size backend.TerminalSizeResult
		call(t, conn, "com.superlogical.terminal.size", p, &size)
		if size.Columns != cols || size.Rows != 24 {
			t.Fatalf("size = %dx%d, want %dx24", size.Columns, size.Rows, cols)
		}
		f.edit(func(*fakeState) {
			if reads != snapshots {
				t.Errorf("read %d snapshots, want %d", reads, snapshots)
			}
		})
	}
	check(96, 0)
	f.edit(func(s *fakeState) { s.snap.Layouts[0].Panes[1].Rect.Width = 110 })
	b.requestRefresh() // event received, snapshot not yet published
	check(110, 1)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(110, 2)
	b.watching.Store(false)
	f.edit(func(s *fakeState) { s.snap.Layouts[0].Panes[1].Rect.Width = 120 })
	check(120, 4) // live view and size both read Herdr without a subscription
}

func TestObserverUsesJSONInput(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	b.hubs["p"] = &hub{control: false}
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *fakeState) {
		if len(s.sentTexts) != 1 || s.sentTexts[0]["text"] != "hi" {
			t.Errorf("sent texts = %v", s.sentTexts)
		}
	})
}

func TestListBlocksSingleSnapshot(t *testing.T) {
	f := newFakeHerdr(t)
	reads := 0
	f.edit(func(s *fakeState) {
		s.addWorkspace("w", "one")
		s.addTab("w", "t1", "a", "b")
		s.addTab("w", "t2", "c")
		s.snap.Panes[1], s.snap.Panes[2] = s.snap.Panes[2], s.snap.Panes[1]
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "session.snapshot" {
				reads++
			}
			return ""
		}
	})
	b := New(f.api)
	r, err := b.SessionListBlocks(t.Context(), nil, &backend.SessionListBlocksParams{SessionID: b.IDs.Rex("session", "w")})
	if err != nil || len(r.Blocks) != 3 {
		t.Fatalf("list blocks = %+v, %v", r, err)
	}
	for i, want := range []string{"a", "c", "b"} {
		if r.Blocks[i].Label != want {
			t.Errorf("block %d = %q, want %q", i, r.Blocks[i].Label, want)
		}
	}
	// The same interleaved snapshot also backs the per-tab view. Grouping
	// a and b together must not overwrite c in either representation.
	snap := b.indexed()
	if snap.Panes[1].ID != "c" || snap.byTab["t2"][0].ID != "c" ||
		len(snap.byTab["t1"]) != 2 || snap.byTab["t1"][1].ID != "b" {
		t.Fatal("grouping panes changed the snapshot or lost a tab's panes")
	}
	f.edit(func(*fakeState) {
		if reads != 1 {
			t.Errorf("read %d snapshots, want 1", reads)
		}
	})
}

// The fresh snapshot already has focus and pane rectangles. Moving focus
// alone should not require exporting the same split tree again.
func TestFocusReusesSplitTree(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w", "one")
		s.addTab("w", "t", "a", "b")
	})
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	sid := b.IDs.Rex("session", "w")
	exports := 0
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "layout.export" {
				exports++
			}
			return ""
		}
	})
	call(t, conn, "session.focus_block", backend.P{"session_id": sid, "block_id": b.IDs.Rex("block", "b")}, nil)
	at, err := b.FocusPlace(t.Context(), sid)
	if err != nil || at.BlockID != b.IDs.Rex("block", "b") {
		t.Fatalf("focus = %+v, %v, want b", at, err)
	}
	call(t, conn, "session.focus_next_pane", backend.P{"session_id": sid, "wrap": true}, nil)
	at, err = b.FocusPlace(t.Context(), sid)
	if err != nil || at.BlockID != b.IDs.Rex("block", "a") {
		t.Fatalf("focus = %+v, %v, want a", at, err)
	}
	f.edit(func(*fakeState) {
		if exports != 0 {
			t.Errorf("focus exported %d layouts, want 0", exports)
		}
	})
}

func TestTerminalWriteUsesSendText(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	c, _ := recordingTerminal(t)
	b.hubs["p"] = &hub{control: true, conn: c}
	target := backend.BlockTarget{BlockID: b.IDs.Rex("block", "p")}
	inputs := []string{"x", "echo hello\r", string(bytes.Repeat([]byte("abc\r"), 1024))}
	for _, data := range inputs {
		if _, err := b.TerminalWrite(t.Context(), nil, target, &backend.TerminalWriteParams{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	f.edit(func(s *fakeState) {
		if len(s.sentTexts) != 3 {
			t.Errorf("got %d pane.send_text calls, want 3", len(s.sentTexts))
			return
		}
		for i, data := range inputs {
			if s.sentTexts[i]["text"] != data {
				t.Errorf("wrong text for write %d", i)
			}
		}
	})
}

// An export can race a split or close. A mismatched cached tree must
// never choose a pane for a subsequent focus command.
func TestFocusAfterRacedExport(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w", "one")
		s.addTab("w", "t", "a", "b")
		s.layouts["t"] = row("a", "gone")
		s.layouts["t"].Focused = "a"
	})
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	f.edit(func(s *fakeState) {
		s.layouts["t"] = row("a", "b")
		s.layouts["t"].Focused = "a"
	})
	sid := b.IDs.Rex("session", "w")
	call(t, conn, "session.focus_next_pane", backend.P{"session_id": sid, "wrap": true}, nil)
	at, err := b.FocusPlace(t.Context(), sid)
	if err != nil || at.BlockID != b.IDs.Rex("block", "b") {
		t.Fatalf("focus = %+v, %v, want b", at, err)
	}
}

func TestRefreshReusesUnchangedSessions(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	sid := b.IDs.Rex("session", "w1")
	call(t, conn, "session.attach", backend.P{"session_id": sid}, nil)
	drain(t, conn)
	old := b.reusable
	if old == nil {
		t.Fatal("no model after initial refresh")
	}
	f.edit(func(s *fakeState) {
		s.snap.Panes[0].AgentStatus = "working"
		s.snap.Workspaces[0].AgentStatus = "working"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := names(drain(t, conn)); !slices.Equal(got, []string{"block_event/program_status_changed"}) {
		t.Fatalf("status-only events = %v", got)
	}
	if b.reusable != old || b.snapshot().Panes[0].AgentStatus != "working" {
		t.Fatal("status-only update must publish the snapshot and keep the model")
	}

	f.edit(func(s *fakeState) { s.snap.Workspaces[1].Label = "new" })
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.reusable == nil || b.reusable.Sessions[1].Label != "new" || old.Sessions[1].Label != "w2" {
		t.Fatal("rename did not produce a new immutable session")
	}
	if &b.reusable.Session(sid).Windows[0] != &old.Session(sid).Windows[0] {
		t.Fatal("renaming w2 rebuilt w1's window")
	}
	list, err := b.SessionList(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	list.Sessions[1].Label = "caller edit"
	again, err := b.SessionList(t.Context(), nil)
	if err != nil || again.Sessions[1].Label != "new" {
		t.Fatalf("cached list after caller edit = %+v, %v", again, err)
	}
}

func TestRefreshCoversOnlyEventsBeforeSnapshot(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b := New(f.api)
	reads := 0
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "session.snapshot" {
				reads++
				if reads == 1 {
					// This change arrives while the first request is in flight.
					b.requestRefresh()
				}
			}
			return ""
		}
	})
	for range 100 {
		b.requestRefresh()
	}
	if len(b.kick) != 1 {
		t.Fatal("expected one pending refresh for the burst")
	}
	<-b.kick
	first := time.Duration(b.stale.Load())
	if err := b.refreshAfter(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if len(b.kick) != 1 {
		t.Fatal("missing refresh for the in-flight change")
	}
	f.edit(func(s *fakeState) { s.snap.Workspaces[1].Label = "later" })
	for _, when := range []time.Duration{first, time.Duration(b.stale.Load())} {
		if err := b.refreshAfter(t.Context(), when); err != nil {
			t.Fatal(err)
		}
	}
	f.edit(func(*fakeState) {
		if reads != 2 || b.snapshot().Workspaces[1].Label != "later" {
			t.Errorf("got %d reads and label %q, want 2 and later", reads, b.snapshot().Workspaces[1].Label)
		}
	})
}

func TestRefreshRetriesRacedExport(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w", "one")
		s.addTab("w", "t", "a", "b")
		s.layouts["t"] = row("a", "gone")
		s.layouts["t"].Focused = "a"
	})
	b, _ := newRexBridge(t, f)
	f.edit(func(s *fakeState) {
		s.layouts["t"] = row("a", "b")
		s.layouts["t"].Focused = "a"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := leaves(b.indexed().roots["t"], nil); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("leaves after retry = %v, want a and b", got)
	}
}

func TestFocusPlaceRejectsUnknownSessionBeforeLookup(t *testing.T) {
	b := New(t.TempDir() + "/absent.sock")
	_, err := b.FocusPlace(t.Context(), "unknown")
	if e, ok := err.(*rex.Error); !ok || e.Code != rex.CodeSessionNotFound {
		t.Fatalf("unknown session = %v, want session_not_found", err)
	}
}

func TestNativeRevisionWithoutVisibleChanges(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b, _ := newRexBridge(t, f)
	sid := b.IDs.Rex("session", "w1")
	for _, tc := range []struct {
		name string
		edit func(*fakeState)
		bump bool
	}{
		{"native focus", func(s *fakeState) { s.snap.Panes[0].Focused = true }, true},
		{"native focus cleared", func(s *fakeState) { s.snap.Panes[0].Focused = false }, true},
		{"agent", func(s *fakeState) { s.snap.Panes[0].Agent = "claude" }, false},
		{"metadata", func(s *fakeState) { s.snap.Panes[0].Tokens = map[string]string{"source": "abc"} }, true},
		{"unchanged metadata", func(s *fakeState) {}, false},
		{"updated metadata", func(s *fakeState) { s.snap.Panes[0].Tokens["source"] = "xyz" }, true},
	} {
		before := b.track.Rev(sid)
		f.edit(tc.edit)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if after := b.track.Rev(sid); (after > before) != tc.bump {
			t.Fatalf("%s: revision %d -> %d, want bump=%v", tc.name, before, after, tc.bump)
		}
	}
}

func TestKeyInputTransport(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	c, sent := recordingTerminal(t)
	b.hubs["p"] = &hub{control: true, conn: c}
	markers := "\x1b[200~hello\x1b[201~"
	bulk := string(bytes.Repeat([]byte("a"), 65))
	for _, text := range []string{markers, bulk} {
		if err := b.sendKey(t.Context(), "p", backend.P{"text": text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "z"}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sent:
		if !bytes.Equal(got, []byte{1, 1, 'z'}) {
			t.Fatalf("direct input = %x, want z", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no direct input for z")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Nothing of the key reached the closed connection, so it goes by
	// pane.send_text instead.
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "y"}); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *fakeState) {
		if len(s.sentTexts) != 3 || s.sentTexts[0]["text"] != markers || s.sentTexts[1]["text"] != bulk || s.sentTexts[2]["text"] != "y" {
			t.Errorf("unexpected fallback or retry: %v", s.sentTexts)
		}
	})
}

// A hub whose connection has already ended is not asked for the key: it
// goes by pane.send_text straight away.
func TestKeyInputSkipsEndedHub(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	done := make(chan struct{})
	close(done)
	b.hubs["p"] = &hub{control: true, conn: nil, done: done}
	if err := b.sendKey(t.Context(), "p", backend.P{"text": "z"}); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *fakeState) {
		if len(s.sentTexts) != 1 || s.sentTexts[0]["text"] != "z" {
			t.Errorf("sent texts = %v, want z", s.sentTexts)
		}
	})
}

// Without Watch, listing and restoring N sessions should still take one
// snapshot. The live exports must continue to filter out closed panes.
func TestBootstrapSingleSnapshot(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b, conn := newRexBridge(t, f)
	one, two := b.IDs.Rex("session", "w1"), b.IDs.Rex("session", "w2")
	var reads, exports int
	f.edit(func(s *fakeState) {
		s.layouts["w1:t1"] = row("new-pane")
		s.failMethod = func(method string, _ map[string]any) string {
			switch method {
			case "session.snapshot":
				reads++
			case "layout.export":
				exports++
			}
			return ""
		}
	})
	var boot backend.SessionBootstrapResult
	call(t, conn, "session.bootstrap", backend.P{
		"event_scope": "session", "attach_session_ids": []string{two, "unknown", one, two},
	}, &boot)
	a := boot.AttachedSessions
	if len(a) != 2 || a[0].Session.SessionID != two || a[1].Session.SessionID != one ||
		len(a[0].View.Windows) != 1 || len(a[1].View.Windows) != 0 {
		t.Fatalf("restored sessions = %+v, want w2 then w1 without its closed pane", a)
	}
	f.edit(func(*fakeState) {
		if reads != 1 || exports != 2 {
			t.Errorf("got %d snapshots and %d exports, want 1 and 2", reads, exports)
		}
		reads, exports = 0, 0
	})
	var preferred backend.SessionBootstrapResult
	call(t, conn, "session.bootstrap", backend.P{"event_scope": "all", "preferred_session_id": two}, &preferred)
	if preferred.SelectedSession == nil || preferred.SelectedSession.Session.SessionID != two {
		t.Fatalf("selected = %+v, want w2", preferred.SelectedSession)
	}
	f.edit(func(*fakeState) {
		if reads != 1 || exports != 1 {
			t.Errorf("preferred got %d snapshots and %d exports, want 1 and 1", reads, exports)
		}
	})
}

func TestBootstrapWatchedMissingSessions(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b, conn := newRexBridge(t, f)
	b.watching.Store(true)
	one, three := b.IDs.Rex("session", "w1"), b.IDs.Rex("session", "w3")
	closed := b.IDs.Rex("session", "closed")
	reads := 0
	f.edit(func(s *fakeState) {
		s.addWorkspace("w3", "third")
		s.addTab("w3", "t3", "p3")
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "session.snapshot" {
				reads++
			}
			return ""
		}
	})
	for _, tt := range []struct {
		ids   []string
		want  []string
		reads int
	}{
		{[]string{}, nil, 0},
		{[]string{"unknown", one}, []string{one}, 0},
		{[]string{three, closed, one}, []string{three, one}, 1},
		{[]string{three}, []string{three}, 1},
	} {
		var boot backend.SessionBootstrapResult
		call(t, conn, "session.bootstrap", backend.P{"event_scope": "all", "attach_session_ids": tt.ids}, &boot)
		var got []string
		for _, a := range boot.AttachedSessions {
			got = append(got, a.Session.SessionID)
		}
		if boot.SelectedSession != nil || !slices.Equal(got, tt.want) {
			t.Fatalf("bootstrap %v selected %+v, attached %v, want only %v", tt.ids, boot.SelectedSession, got, tt.want)
		}
		f.edit(func(*fakeState) {
			if reads != tt.reads {
				t.Fatalf("after %v got %d snapshots, want %d", tt.ids, reads, tt.reads)
			}
		})
	}
}
