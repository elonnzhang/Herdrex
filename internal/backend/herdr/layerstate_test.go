package herdr

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// session.set_layer_state keeps a minimized layer in the view with state
// "minimized", refuses the tiled layer and bad arguments in the real
// server's words, and moves Herdr's focus off a layer it minimizes.
func TestSetLayerState(t *testing.T) {
	focused := "w1:p1"
	f := newRecordHerdr(t, func(c herdrCall) string {
		switch c.Method {
		case "session.snapshot":
			return `{"type":"session_snapshot","snapshot":{"workspaces":[{"workspace_id":"w1","active_tab_id":"w1:t1"}],` +
				`"tabs":[{"workspace_id":"w1","tab_id":"w1:t1"}],"panes":[` +
				`{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"},{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p2"}]}}`
		case "layout.export":
			return fmt.Sprintf(`{"type":"layout_export","layout":{"focused_pane_id":%q,"root":{"type":"split","direction":"right","ratio":0.5,`+
				`"first":{"type":"pane","pane_id":"w1:p1"},"second":{"type":"pane","pane_id":"w1:p2"}}}}`, focused)
		case "pane.get":
			return fmt.Sprintf(`{"type":"pane_info","pane":{"workspace_id":"w1","tab_id":"w1:t1","pane_id":%q}}`, c.Params["pane_id"])
		}
		return ""
	})
	b, conn := f.connect(t)
	session := b.IDs.Rex("session", "w1")
	S := func(m backend.P) backend.P { m["session_id"] = session; return m }
	call(t, conn, "session.attach", S(backend.P{}), nil)
	var fl struct {
		LayerID string `json:"layer_id"`
	}
	call(t, conn, "session.float_block", S(backend.P{"block_id": b.IDs.Rex("block", "w1:p2"), "bounds": []float64{0.1, 0.1, 0.5, 0.5}}), &fl)
	states := func() []string {
		var v rex.View
		call(t, conn, "session.view", S(backend.P{}), &v)
		var out []string
		for _, l := range v.Windows[0].Layers {
			out = append(out, l.State)
		}
		return out
	}
	for _, tc := range []struct {
		args backend.P
		want string
	}{
		{backend.P{"layer_id": b.IDs.Rex("layer", "w1:t1"), "state": "minimized"}, "cannot change tiled layer state " + b.IDs.Rex("layer", "w1:t1")},
		{backend.P{"layer_id": fl.LayerID, "state": "bogus"}, "input: validating: state must be 'normal' or 'minimized'"},
		{backend.P{"layer_id": fl.LayerID, "state": "minimized", "focus": true}, "input: validating: focus needs state to be 'normal'"},
	} {
		var re *rex.Error
		if err := conn.Call(t.Context(), "session.set_layer_state", S(tc.args), nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Message != tc.want {
			t.Errorf("%v: %v, want %q", tc.args, err, tc.want)
		}
	}
	focused = "w1:p2"
	f.inputs(0)
	call(t, conn, "session.set_layer_state", S(backend.P{"layer_id": fl.LayerID, "state": "minimized"}), nil)
	if got := states(); !reflect.DeepEqual(got, []string{"", "minimized"}) {
		t.Errorf("after minimize: states %q", got)
	}
	want := []herdrCall{{"pane.focus", map[string]any{"pane_id": "w1:p1"}}}
	if got := f.inputs(0); !reflect.DeepEqual(got, want) {
		t.Errorf("minimizing the focused layer sent %v, want %v", got, want)
	}
	call(t, conn, "session.set_layer_state", S(backend.P{"layer_id": fl.LayerID, "state": "normal"}), nil)
	if got := states(); !reflect.DeepEqual(got, []string{"", ""}) {
		t.Errorf("after normal: states %q", got)
	}
}
