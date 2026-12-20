package backend

import "testing"

func TestMouseCoords(t *testing.T) {
	for _, tc := range []struct {
		p        P
		col, row int
	}{
		{P{"x": 4.0, "y": 2.0}, 5, 3},
		{P{"column": 0.0, "row": 9.0}, 1, 10},
		{P{"col": 7.0}, 8, 1},
		{P{"x": 1.0, "column": 9.0}, 2, 1},
		{P{}, 1, 1},
		{P{"x": -5.0, "y": -1.0}, 1, 1},
	} {
		if col, row := mouseCoords(tc.p); col != tc.col || row != tc.row {
			t.Errorf("mouseCoords(%v) = %d,%d, want %d,%d", tc.p, col, row, tc.col, tc.row)
		}
	}
}

func TestMouseModBits(t *testing.T) {
	for mods, want := range map[string]int{"": 0, "shift": 4, "alt+ctrl": 24, "shift+alt+ctrl": 28, "super": 0} {
		if got := mouseModBits(mods); got != want {
			t.Errorf("mouseModBits(%q) = %d, want %d", mods, got, want)
		}
	}
}

func TestMotionDragButton(t *testing.T) {
	for _, tc := range []struct {
		p    P
		btn  int
		held bool
	}{
		{P{"buttons": map[string]any{"middle": true}}, 1, true},
		{P{"buttons": map[string]any{"left": false}, "button": "right"}, 2, true},
		{P{"buttons": []any{"right"}}, 2, true},
		{P{"buttons": "left+right"}, 0, true},
		{P{"button": "middle"}, 1, true},
		{P{}, 0, false},
	} {
		if btn, held := motionDragButton(tc.p); btn != tc.btn || held != tc.held {
			t.Errorf("motionDragButton(%v) = %d,%v, want %d,%v", tc.p, btn, held, tc.btn, tc.held)
		}
	}
}

func TestEncodeMouseEvent(t *testing.T) {
	for _, tc := range []struct {
		p    P
		want string
	}{
		{P{"action": "press", "button": "left", "x": 4.0, "y": 2.0}, "\x1b[<0;5;3M"},
		{P{"action": "down", "button": "left", "mods": "shift", "x": 4.0, "y": 2.0}, "\x1b[<4;5;3M"},
		{P{"action": "release", "button": "right", "x": 4.0, "y": 2.0}, "\x1b[<2;5;3m"},
		{P{"action": "down", "button": "wheel_down", "x": 0.0, "y": 0.0}, "\x1b[<65;1;1M"},
		{P{"action": "up", "button": "wheel_up"}, ""},
		{P{"action": "drag", "button": "middle", "x": 1.0, "y": 1.0}, "\x1b[<33;2;2M"},
		{P{"action": "drag", "x": 1.0, "y": 1.0}, "\x1b[<32;2;2M"},
		{P{"action": "drag", "button": "seven"}, ""},
		{P{"action": "press", "button": "foo"}, ""},
		{P{"action": "scroll", "button": "left"}, ""},
		{P{"action": "motion", "buttons": map[string]any{"right": true}, "x": 1.0, "y": 1.0}, "\x1b[<34;2;2M"},
		{P{"action": "motion", "buttons": []any{"middle"}, "x": 1.0, "y": 1.0}, "\x1b[<33;2;2M"},
		{P{"action": "motion", "x": 1.0, "y": 1.0}, "\x1b[<35;2;2M"},
		{P{"action": "move", "mods": "ctrl", "x": 1.0, "y": 1.0}, "\x1b[<51;2;2M"},
	} {
		if got := string(EncodeMouseEvent(tc.p)); got != tc.want {
			t.Errorf("EncodeMouseEvent(%v) = %q, want %q", tc.p, got, tc.want)
		}
	}
}

func TestEncodeWheelEvent(t *testing.T) {
	for _, tc := range []struct {
		p    P
		want string
	}{
		{P{"x": 3.0, "y": 10.0, "delta_x": 0.0, "delta_y": 0.0}, ""},
		{P{"x": 2.0, "y": 4.0, "delta_y": -1.0, "delta_mode": "line"}, "\x1b[<64;3;5M"},
		{P{"delta_y": 3.0, "delta_mode": "pages"}, "\x1b[<65;1;1M"},
		{P{"delta_x": -2.0}, "\x1b[<66;1;1M"},
		{P{"delta_x": 2.0, "mods": "alt"}, "\x1b[<75;1;1M"},
		{P{"delta_x": 5.0, "delta_y": -1.0}, "\x1b[<64;1;1M"},
	} {
		got, err := EncodeWheelEvent(tc.p)
		if err != nil || string(got) != tc.want {
			t.Errorf("EncodeWheelEvent(%v) = %q, %v, want %q", tc.p, got, err, tc.want)
		}
	}
	if _, err := EncodeWheelEvent(P{"delta_y": 1.0, "delta_mode": "furlong"}); err == nil {
		t.Error("unknown delta_mode: no error")
	}
}
