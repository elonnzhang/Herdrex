package herdr

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// While Watch is subscribed, session.view joins the last refresh's snapshot
// with each tab's live layout. Herdr may have changed in between: a closed
// tab is left out, and the layout and the blocks keep only the panes both
// know of, until the next refresh. Other layout errors still fail the view.
func TestViewBetweenRefreshes(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addTab("w1", "w1:t2", "w1:p3")
	})
	b, conn := newRexBridge(t, f)
	b.watching.Store(true) // as while Watch holds its subscription
	sid := b.IDs.Rex("session", "w1")
	f.edit(func(s *fakeState) {
		delete(s.layouts, "w1:t2")                 // the tab closed
		s.layouts["w1:t1"] = row("w1:p1", "w1:p4") // p2 closed, p4 opened
		s.layouts["w1:t1"].Focused = "w1:p1"
	})
	for _, method := range []string{"session.view", "session.attach"} {
		var r struct {
			rex.View
			Nested *rex.View `json:"view"`
		}
		call(t, conn, method, backend.P{"session_id": sid}, &r)
		v := &r.View
		if r.Nested != nil {
			v = r.Nested
		}
		if len(v.Windows) != 1 || v.Windows[0].WindowID != b.IDs.Rex("window", "w1:t1") {
			t.Fatalf("%s: windows %+v, want only w1:t1", method, v.Windows)
		}
		l := v.Windows[0].Layers[0]
		var blocks []string
		for _, x := range l.Blocks {
			blocks = append(blocks, x.BlockID)
		}
		want := []string{b.IDs.Rex("block", "w1:p1")}
		if l.Layout == nil || l.Layout.BlockID != want[0] || !slices.Equal(blocks, want) {
			t.Errorf("%s: layout %+v with blocks %v, want the leaf and block of w1:p1 only", method, l.Layout, blocks)
		}
	}
	f.edit(func(s *fakeState) { s.layoutErr = "internal_error" })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := conn.Call(ctx, "session.view", backend.P{"session_id": sid}, nil); err == nil {
		t.Error("session.view hid a layout.export failure")
	}
}

func TestWorkspaceRevisionAfterRefresh(t *testing.T) {
	f := twoWorkspaceHerdr(t)
	b, _ := newRexBridge(t, f)
	b.watching.Store(true)
	one, two := b.IDs.Rex("session", "w1"), b.IDs.Rex("session", "w2")
	second := b.track.Rev(two)
	first := b.bump("w1")
	if first == 0 || b.track.Rev(two) != second {
		t.Fatalf("bump w1 = %d, w2 revision = %d, want %d", first, b.track.Rev(two), second)
	}
	f.edit(func(s *fakeState) {
		s.snap.Panes[0].CWD = "/tmp/work"
		s.snap.Panes[0].AgentStatus = "working"
		s.addTab("w2", "w2:t2", "w2:p2")
		s.snap.Workspaces[1].ActiveTabID = "w2:t2"
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.track.Rev(one) != int64(first) || b.track.Rev(two) <= second {
		t.Fatal("only the workspace with a new tab should get a new revision")
	}
	v, err := b.view(t.Context(), two)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Windows) != 2 || backend.Val(v.ActiveWindowID) != b.IDs.Rex("window", "w2:t2") || backend.Val(v.Windows[0].WindowID) != b.IDs.Rex("window", "w2:t1") {
		t.Fatalf("wrong workspace after refresh: %+v", v)
	}
	if b.snapshot().Panes[0].CWD != "/tmp/work" {
		t.Fatal("signature normalization changed the snapshot")
	}
}

func TestAgreePreservesSnapshotAndExport(t *testing.T) {
	s := fakeState{layouts: map[string]*jsonapi.LayoutNode{}}
	s.addWorkspace("w", "one")
	s.addTab("w", "t", "a", "b", "c", "d")
	live := row("c", "new", "a")
	live.Focused, live.Zoomed = "new", true
	panes, root := agree("t", s.snap.Panes, live)
	if len(panes) != 2 || panes[0].ID != "a" || panes[1].ID != "c" {
		t.Fatalf("panes = %+v, want a and c in snapshot order", panes)
	}
	if root == nil || root.Focused != "" || root.Zoomed || !slices.Equal(leaves(root, nil), []string{"c", "a"}) {
		t.Fatalf("layout = %+v, want c then a without focus or zoom", root)
	}
	if s.snap.Panes[1].ID != "b" || live.Focused != "new" || !live.Zoomed ||
		!slices.Equal(leaves(live, nil), []string{"c", "new", "a"}) {
		t.Fatal("filtering changed the snapshot or live tree")
	}
}
