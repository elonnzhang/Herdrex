package herdr

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
)

// What the backend keeps per pane goes when the pane closes, and a closed
// workspace's revision goes with it.
func TestClosedPaneStateGoes(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	b, _ := newRexBridge(t, f)
	sizes := func() map[string]int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return map[string]int{
			"fgs": len(b.fgs), "themes": len(b.themes), "sizes": len(b.sizes),
			"statuses": len(b.statuses), "exited": len(b.exited),
			"wheel": len(b.wheel), "drags": len(b.drags), "scrolled": len(b.scrolled), "sessions": b.track.Sessions(),
			"layouts": len(b.layoutCache),
		}
	}
	b.mu.Lock()
	for _, pane := range []string{"w1:p1", "w1:p2", "w2:p1"} {
		block := b.IDs.Rex("block", pane)
		b.fgs[block] = &backend.Child{PID: 1}
		b.themes[block] = map[string]any{}
		b.sizes[block] = term.Size{Cols: 80, Rows: 24}
		b.statuses[pane] = status{state: "idle"}
		b.exited[pane] = true
		b.wheel[pane] = 0.5
		b.drags[dragKey{"client:a", pane}] = &drag{}
		b.scrolled[pane] = true
	}
	b.mu.Unlock()
	before := sizes()

	f.edit(func(s *fakeState) {
		s.snap.Workspaces = s.snap.Workspaces[:1]
		s.snap.Tabs = s.snap.Tabs[:1]
		s.snap.Panes = s.snap.Panes[:1] // w1:p2 and w2's pane closed
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, n := range sizes() {
		if want := 1; n != want {
			t.Errorf("%s: %d entries (%d before), want %d", name, n, before[name], want)
		}
	}
}
