package bridge

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

// Herdr's pane.swap focuses its source pane. Rex keeps focus on the block that
// had it, and leaves it alone when neither block had it, as the real server
// does (docs/PROTOCOL.md 7.3).
func TestSwapKeepsFocus(t *testing.T) {
	// Like Herdr's, the snapshot has each tab's focused pane.
	const snapshot = `{"type":"session_snapshot","snapshot":{"workspaces":[{"workspace_id":"w1","active_tab_id":"w1:t1"}],` +
		`"tabs":[{"workspace_id":"w1","tab_id":"w1:t1"}],"panes":[` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"},` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p2"},` +
		`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p3"}],` +
		`"layouts":[{"workspace_id":"w1","tab_id":"w1:t1","focused_pane_id":%q}]}}`
	for _, tc := range []struct {
		focused string
		want    []herdrCall
	}{
		{"w1:p1", []herdrCall{{"pane.swap", map[string]any{"source_pane_id": "w1:p1", "target_pane_id": "w1:p2"}}}},
		{"w1:p2", []herdrCall{{"pane.swap", map[string]any{"source_pane_id": "w1:p2", "target_pane_id": "w1:p1"}}}},
		{"w1:p3", []herdrCall{
			{"pane.swap", map[string]any{"source_pane_id": "w1:p1", "target_pane_id": "w1:p2"}},
			{"pane.focus", map[string]any{"pane_id": "w1:p3"}},
		}},
	} {
		t.Run(tc.focused, func(t *testing.T) {
			f := newRecordHerdr(t, func(c herdrCall) string {
				switch c.Method {
				case "session.snapshot":
					return fmt.Sprintf(snapshot, tc.focused)
				case "layout.export":
					return fmt.Sprintf(`{"type":"layout_export","layout":{"focused_pane_id":%q,"root":{"type":"split","direction":"right","ratio":0.5,`+
						`"first":{"type":"pane","pane_id":"w1:p1"},"second":{"type":"split","direction":"down","ratio":0.5,`+
						`"first":{"type":"pane","pane_id":"w1:p2"},"second":{"type":"pane","pane_id":"w1:p3"}}}}}`, tc.focused)
				case "pane.get":
					return `{"type":"pane_info","pane":{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"}}`
				}
				return ""
			})
			b, conn := f.connect(t)
			session := b.IDs.Rex("session", "w1")
			if err := conn.Call(t.Context(), "session.view", map[string]any{"session_id": session}, nil); err != nil {
				t.Fatal(err)
			}
			f.inputs(0)
			err := conn.Call(t.Context(), "session.swap_blocks", map[string]any{
				"session_id": session, "block_id": b.IDs.Rex("block", "w1:p1"), "other_block_id": b.IDs.Rex("block", "w1:p2"),
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.inputs(0); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("focus %s: Herdr got %v, want %v", tc.focused, got, tc.want)
			}
		})
	}
}

// server.status reports when the bridge started, the same on every call, as
// the real server reports its own start.
func TestStatusStartedAt(t *testing.T) {
	f := newRecordHerdr(t, nil)
	b, conn := f.connect(t)
	var first, second struct {
		StartedAt string `json:"started_at"`
	}
	if err := conn.Call(t.Context(), "server.status", nil, &first); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := conn.Call(t.Context(), "server.status", nil, &second); err != nil {
		t.Fatal(err)
	}
	want := b.epoch.UTC().Format(time.RFC3339)
	if first.StartedAt != want || second.StartedAt != want {
		t.Errorf("started_at %q then %q, want %q", first.StartedAt, second.StartedAt, want)
	}
}
