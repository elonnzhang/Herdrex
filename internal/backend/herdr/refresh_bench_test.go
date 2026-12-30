package herdr

import (
	"fmt"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// Measure snapshot conversion without the cost of a Herdr socket round trip.
func BenchmarkModelLocked(b *testing.B) {
	for _, n := range []int{8, 128, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h := New("/tmp/bench.sock")
			snap := &jsonapi.Snapshot{}
			trees := make(map[string]*jsonapi.LayoutNode)
			for i := range n {
				w, t, p := fmt.Sprintf("w%d", i), fmt.Sprintf("t%d", i), fmt.Sprintf("p%d", i)
				snap.Workspaces = append(snap.Workspaces, jsonapi.Workspace{ID: w, ActiveTabID: t})
				snap.Tabs = append(snap.Tabs, jsonapi.Tab{ID: t, WorkspaceID: w})
				snap.Panes = append(snap.Panes, jsonapi.Pane{ID: p, TabID: t, WorkspaceID: w})
				snap.Layouts = append(snap.Layouts, jsonapi.TabLayout{TabID: t, WorkspaceID: w, FocusedPaneID: p})
				trees[t] = &jsonapi.LayoutNode{Type: "pane", PaneID: p, Focused: p}
			}
			h.registerIDs(snap)
			h.mu.Lock()
			defer h.mu.Unlock()
			b.ReportAllocs()
			for b.Loop() {
				m := h.modelLocked(h.indexSnapshot(snap, trees, nil), nil)
				if len(m.Sessions) != n {
					b.Fatal("missing sessions")
				}
			}
		})
	}
}

// A view reads the selected tab over a real Unix socket. A revision bump
// (e.g. after an owner change) uses the layout cache without querying Herdr.
func BenchmarkWorkspace(b *testing.B) {
	for _, n := range []int{8, 128, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			f := newFakeHerdr(b)
			h := New(f.api)
			f.edit(func(s *fakeState) {
				for i := range n {
					w := fmt.Sprintf("w%d", i)
					s.addWorkspace(w, w)
					s.addTab(w, w+":t1", w+":p1")
				}
				h.snap = h.indexSnapshot(&s.snap, s.layouts, nil)
				for tab, root := range s.layouts {
					h.layoutCache[tab] = tree{root: root}
				}
			})
			h.registerIDs(h.snap.Snapshot)
			h.watching.Store(true)
			id := h.IDs.Rex("session", "w0")
			b.Run("View", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					v, err := h.view(b.Context(), id)
					if err != nil || len(v.Windows) != 1 {
						b.Fatalf("view: %v, %v", v, err)
					}
				}
			})
			b.Run("Bump", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if h.bump("w0") == 0 {
						b.Fatal("missing revision")
					}
				}
			})
		})
	}
}

// Measure the part of a rename under the backend lock, after the snapshot
// has been read and compared. Both indexes refer to the same layout trees.
func BenchmarkApplyRename(b *testing.B) {
	for _, n := range []int{8, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h := New("/tmp/bench.sock")
			s := fakeState{layouts: map[string]*jsonapi.LayoutNode{}}
			for i := range n {
				w := fmt.Sprintf("w%d", i)
				s.addWorkspace(w, w)
				s.addTab(w, w+":t1", w+":p1")
			}
			h.registerIDs(&s.snap)
			base := h.indexSnapshot(&s.snap, s.layouts, nil)
			other := s.snap
			other.Workspaces = append([]jsonapi.Workspace(nil), s.snap.Workspaces...)
			other.Workspaces[n-1].Label = "renamed"
			a := h.indexSnapshot(&other, s.layouts, base)
			c := h.indexSnapshot(&s.snap, s.layouts, a)
			h.mu.Lock()
			defer h.mu.Unlock()
			h.applyLocked(base)
			b.ReportAllocs()
			for b.Loop() {
				if events := h.applyLocked(a); len(events) != 2 {
					b.Fatalf("got %d events, want label and view", len(events))
				}
				a, c = c, a
			}
		})
	}
}

// The common case has the same panes in the snapshot and live split tree.
func BenchmarkAgree(b *testing.B) {
	for _, n := range []int{1, 32, 128} {
		panes := make([]jsonapi.Pane, n)
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("p%d", i)
			panes[i] = jsonapi.Pane{ID: ids[i], TabID: "t"}
		}
		root := row(ids...)
		root.Focused = ids[0]
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, l := agree("t", panes, root)
				if len(out) != n || l != root {
					b.Fatal("changed a matching layout")
				}
			}
		})
	}
}
