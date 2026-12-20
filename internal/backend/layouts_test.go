package backend

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

func TestLayoutOf(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		required bool
		want     string // the layout as JSON, or the error as code: message
	}{
		{"", false, `{"block":{"flavor":"com.superlogical.terminal.shell"}}`},
		{"null", false, `{"block":{"flavor":"com.superlogical.terminal.shell"}}`},
		{"", true, "bad_request: layout is required"},
		{`[1]`, false, "bad_request: layout must be an object"},
		{`{"block":{"label":"x"}}`, true, `{"block":{"label":"x"}}`},
		{`{"block":{"flavor":"browser"}}`, false, "not_found: no creator provides flavor browser"},
		{`{}`, false, "bad_request: layout node needs block or split"},
		{`{"split":{"direction":"diagonal"}}`, false, `bad_request: split direction must be "horizontal" or "vertical"`},
		{`{"split":{"direction":"vertical","ratio":1,"before":{"block":{}},"after":{"block":{}}}}`, false, "bad_request: ratio must be between 0 and 1"},
		{`{"split":{"direction":"vertical","before":{"block":{}}}}`, false, "bad_request: split needs before and after"},
		{`{"split":{"direction":"vertical","before":{"block":{}},"after":{"split":{"direction":"up"}}}}`, false, `bad_request: split direction must be "horizontal" or "vertical"`},
		{`{"split":{"direction":"horizontal","ratio":0.3,"before":{"block":{}},"after":{"block":{}}}}`, false, `{"split":{"after":{"block":{}},"before":{"block":{}},"direction":"horizontal","ratio":0.3}}`},
	} {
		n, err := LayoutOf(json.RawMessage(tc.raw), tc.required)
		got := ""
		if err != nil {
			var re *rex.Error
			if !errors.As(err, &re) {
				t.Fatalf("LayoutOf(%s): err %v is not a Rex error", tc.raw, err)
			}
			got = re.Code + ": " + re.Message
		} else {
			b, _ := json.Marshal(n)
			got = string(b)
		}
		if got != tc.want {
			t.Errorf("LayoutOf(%q, %v) = %s, want %s", tc.raw, tc.required, got, tc.want)
		}
	}
}

func TestFirstBlockNode(t *testing.T) {
	leaf := map[string]any{"label": "first"}
	n := P{"split": map[string]any{
		"before": map[string]any{"split": map[string]any{"before": map[string]any{"block": leaf}, "after": map[string]any{}}},
		"after":  map[string]any{"block": map[string]any{"label": "second"}},
	}}
	if got := FirstBlockNode(n); got.Str("label") != "first" {
		t.Errorf("FirstBlockNode = %v, want the first leaf", got)
	}
	if got := FirstBlockNode(P{"split": map[string]any{}}); got != nil {
		t.Errorf("FirstBlockNode(split without before) = %v, want nil", got)
	}
	if got := FirstBlockNode(nil); got != nil {
		t.Errorf("FirstBlockNode(nil) = %v, want nil", got)
	}
}

func TestParseBounds(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want [4]float64
		ok   bool
	}{
		{[]any{0.1, 0.2, 0.5, 0.5}, [4]float64{0.1, 0.2, 0.5, 0.5}, true},
		{map[string]any{"x": 0.0, "y": 0.5, "w": 1.0, "h": 0.5}, [4]float64{0, 0.5, 1, 0.5}, true},
		{map[string]any{"x": 0.25, "y": 0.0, "width": 0.5, "height": 0.25}, [4]float64{0.25, 0, 0.5, 0.25}, true},
		{[]any{0.5, 0.0, 0.5 + 5e-10, 1.0}, [4]float64{0.5, 0, 0.5, 1}, true},
		{[]any{0.5, 0.0, 0.6, 1.0}, [4]float64{0.5, 0, 0.6, 1}, false},
		{[]any{0.0, 0.0, 0.0, 1.0}, [4]float64{0, 0, 0, 1}, false},
		{[]any{-0.1, 0.0, 0.5, 0.5}, [4]float64{-0.1, 0, 0.5, 0.5}, false},
		{[]any{0.0, 0.0, 0.5}, [4]float64{}, false},
		{[]any{0.0, "0", 0.5, 0.5}, [4]float64{}, false},
		{"0 0 1 1", [4]float64{}, false},
	} {
		if got, ok := ParseBounds(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("ParseBounds(%v) = %v, %v, want %v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
