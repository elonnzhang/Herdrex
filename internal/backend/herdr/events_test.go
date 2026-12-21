package herdr

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// The events a Herdr-side change brings, in the order the real server sends
// them (events.go): block_created first, then window and label events and
// block_closed, then session_view_changed, and last the block_closed of a
// window that closed. A block whose program exited closes before its window.
func TestDiffOrder(t *testing.T) {
	setup := func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addTab("w1", "w1:t2", "w1:p3")
	}
	for _, tc := range []struct {
		name   string
		change func(*fakeState)
		exited string // a pane whose program exited first
		want   []string
	}{
		{"new pane", func(s *fakeState) {
			s.snap.Panes = append(s.snap.Panes, jsonapi.Pane{ID: "w1:p4", TabID: "w1:t1", WorkspaceID: "w1"})
		}, "", []string{"block_created", "block_event/process_changed", "session_view_changed"}},
		{"new tab", func(s *fakeState) {
			s.addTab("w1", "w1:t3", "w1:p4")
		}, "", []string{"block_created", "block_event/process_changed", "window_created", "session_view_changed"}},
		{"closed pane", func(s *fakeState) {
			s.snap.Panes = deletePane(s.snap.Panes, "w1:p2")
		}, "", []string{"block_closed", "session_view_changed"}},
		{"closed tab", func(s *fakeState) {
			s.snap.Tabs = s.snap.Tabs[:1]
			s.snap.Panes = deletePane(s.snap.Panes, "w1:p3")
		}, "", []string{"window_closed", "session_view_changed", "block_closed"}},
		{"exited in its own tab", func(s *fakeState) {
			s.snap.Tabs = s.snap.Tabs[:1]
			s.snap.Panes = deletePane(s.snap.Panes, "w1:p3")
		}, "w1:p3", []string{"block_event/child_exited", "block_closed", "window_closed", "session_view_changed"}},
		{"labels and focus", func(s *fakeState) {
			s.snap.Tabs[0].Label = "renamed"
			s.snap.Workspaces[0].Label = "uno"
			s.snap.Workspaces[0].ActiveTabID = "w1:t2"
		}, "", []string{"window_label_changed", "active_window_changed", "session_label_changed", "session_view_changed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHerdr(t)
			f.edit(setup)
			b, conn := newRexBridge(t, f)
			call(t, conn, "session.attach", backend.P{"session_id": b.IDs.Rex("session", "w1")}, nil)
			drain(t, conn)
			if tc.exited != "" {
				b.paneExited(json.RawMessage(`{"pane_id":"` + tc.exited + `"}`))
			}
			f.edit(tc.change)
			if err := b.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := names(drain(t, conn)); !slices.Equal(got, tc.want) {
				t.Errorf("events %v, want %v", got, tc.want)
			}
		})
	}
}

func deletePane(ps []jsonapi.Pane, id string) []jsonapi.Pane {
	return slices.DeleteFunc(ps, func(p jsonapi.Pane) bool { return p.ID == id })
}

// A closed workspace sends block_closed for each of its panes, then
// session_destroyed, as the real server does for session.destroy.
func TestDestroyClosesBlocks(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	b, conn := newRexBridge(t, f)
	call(t, conn, "session.attach_all", backend.P{"event_scope": "all"}, nil)
	drain(t, conn)
	f.edit(func(s *fakeState) {
		s.snap.Workspaces = s.snap.Workspaces[1:]
		s.snap.Tabs = s.snap.Tabs[1:]
		s.snap.Panes = s.snap.Panes[2:]
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	evs := drain(t, conn)
	want := []string{"block_closed", "block_closed", "session_destroyed"}
	if got := names(evs); !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	for i, pane := range []string{"w1:p1", "w1:p2"} {
		var p struct {
			BlockID string `json:"block_id"`
		}
		json.Unmarshal(evs[i].Payload, &p)
		if p.BlockID != b.IDs.Rex("block", pane) {
			t.Errorf("block_closed %d is %s, want %s", i, p.BlockID, pane)
		}
	}
}

// While Watch is not subscribed (e.g. during reconnect), session.list,
// session.attach and session.bootstrap must keep the Tracker synchronized so
// the next refresh does not re-emit block_created for blocks already in the
// attached views.
func TestUnsubscribedAttachNoDuplicateEvents(t *testing.T) {
	t.Run("list and attach while unsubscribed", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "one")
			s.addTab("w1", "w1:t1", "w1:p1")
		})
		b := registered(f.api)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		conn, _ := rexTestClient(t, b)

		f.edit(func(s *fakeState) {
			s.snap.Panes = append(s.snap.Panes, jsonapi.Pane{ID: "w1:p2", TabID: "w1:t1", WorkspaceID: "w1"})
			s.snap.Layouts[0].Panes = append(s.snap.Layouts[0].Panes, jsonapi.LayoutPane{PaneID: "w1:p2", Rect: jsonapi.Rect{X: 80, Width: 80, Height: 24}})
			s.layouts["w1:t1"] = row("w1:p1", "w1:p2")
			s.layouts["w1:t1"].Focused = "w1:p1"

			s.addWorkspace("w2", "two")
			s.addTab("w2", "w2:t1", "w2:p1", "w2:p2")
		})

		var listed backend.SessionListResult
		call(t, conn, "session.list", nil, &listed)
		if len(listed.Sessions) != 2 {
			t.Fatalf("session.list returned %d sessions, want 2: %+v", len(listed.Sessions), listed.Sessions)
		}

		s1, s2 := b.IDs.Rex("session", "w1"), b.IDs.Rex("session", "w2")
		var a2 backend.SessionAttachResult
		call(t, conn, "session.attach", backend.P{"session_id": s2}, &a2)
		if a2.View.Revision <= 0 {
			t.Fatalf("w2 attach revision = %d, want > 0", a2.View.Revision)
		}
		if len(a2.View.Windows) != 1 || len(a2.View.Windows[0].Layers) != 1 || len(a2.View.Windows[0].Layers[0].Blocks) != 2 {
			t.Fatalf("w2 attach view = %+v, want 1 window with 2 blocks", a2.View)
		}

		var a1 backend.SessionAttachResult
		call(t, conn, "session.attach", backend.P{"session_id": s1}, &a1)
		if len(a1.View.Windows) != 1 || len(a1.View.Windows[0].Layers) != 1 || len(a1.View.Windows[0].Layers[0].Blocks) != 2 {
			t.Fatalf("w1 attach view = %+v, want 1 window with 2 blocks", a1.View)
		}

		drain(t, conn)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := names(drain(t, conn)); len(got) != 0 {
			t.Fatalf("refresh after attach emitted duplicate events %v, want none", got)
		}
	})

	t.Run("bootstrap while unsubscribed", func(t *testing.T) {
		f := newFakeHerdr(t)
		f.edit(func(s *fakeState) {
			s.addWorkspace("w1", "one")
			s.addTab("w1", "w1:t1", "w1:p1")
		})
		b := registered(f.api)
		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		f.edit(func(s *fakeState) {
			s.addWorkspace("w2", "two")
			s.addTab("w2", "w2:t1", "w2:p1")
			// Put w2 first so default bootstrap selects it.
			s.snap.Workspaces = []jsonapi.Workspace{s.snap.Workspaces[1], s.snap.Workspaces[0]}
		})

		conn, _ := rexTestClient(t, b)
		var boot backend.SessionBootstrapResult
		call(t, conn, "session.bootstrap", backend.P{"event_scope": "all"}, &boot)
		if boot.ServerStatus.SessionCount != 2 {
			t.Fatalf("bootstrap session_count = %d, want 2", boot.ServerStatus.SessionCount)
		}
		if len(boot.AttachAll.Sessions) != 2 {
			t.Fatalf("bootstrap attach_all sessions = %d, want 2", len(boot.AttachAll.Sessions))
		}
		w2ID := b.IDs.Rex("session", "w2")
		if boot.SelectedSession == nil || boot.SelectedSession.Session.SessionID != w2ID {
			t.Fatalf("bootstrap selected_session = %+v, want %s", boot.SelectedSession, w2ID)
		}
		if got := names(drain(t, conn)); len(got) != 0 {
			t.Fatalf("bootstrap emitted events %v, want none", got)
		}

		if err := b.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := names(drain(t, conn)); len(got) != 0 {
			t.Fatalf("refresh after bootstrap emitted duplicate events %v, want none", got)
		}
	})
}
