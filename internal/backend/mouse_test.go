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

func TestMouseModeEncoding(t *testing.T) {
	press := EncodeMouseEvent(P{"action": "down", "button": "left", "x": float64(4), "y": float64(2)})
	hover := EncodeMouseEvent(P{"action": "move", "x": float64(4), "y": float64(2)})
	drag := EncodeMouseEvent(P{"action": "drag", "button": "left", "x": float64(4), "y": float64(2)})
	release := EncodeMouseEvent(P{"action": "up", "button": "left", "x": float64(4), "y": float64(2)})
	far := EncodeMouseEvent(P{"action": "down", "button": "left", "x": float64(300), "y": float64(2)})

	var m MouseModes
	m.Feed([]byte("\x1b[?1000h"))
	md := m.Mode()
	if got := md.Encode(press); string(got) != "\x1b[M\x20\x25\x23" {
		t.Errorf("X10 press = %q", got)
	}
	if got := md.Encode(release); string(got) != "\x1b[M\x23\x25\x23" {
		t.Errorf("X10 release = %q", got)
	}
	if md.Encode(drag) != nil || md.Encode(hover) != nil || md.Encode(far) != nil {
		t.Error("1000 without 1006 reported motion, or a cell past 223")
	}
	m.Feed([]byte("\x1b[?1002h\x1b[?1006h"))
	md = m.Mode()
	if string(md.Encode(drag)) != string(drag) || md.Encode(hover) != nil || string(md.Encode(far)) != string(far) {
		t.Errorf("1002+1006: drag %q hover %q far %q", md.Encode(drag), md.Encode(hover), md.Encode(far))
	}
	m.Feed([]byte("\x1b[?1003h"))
	if md = m.Mode(); string(md.Encode(hover)) != string(hover) {
		t.Errorf("1003 hover = %q", md.Encode(hover))
	}
	m.Feed([]byte("\x1b[?1003l"))
	if m.Mode().Encode(press) != nil {
		t.Error("mouse off still reports")
	}
	var seeded MouseModes
	seeded.Seed(true, false, false, true, false)
	if got := seeded.Mode().Encode(press); string(got) != string(press) {
		t.Errorf("seeded 1000+1006 press = %q", got)
	}
}

func TestHardenedInputModes(t *testing.T) {
	var mt MouseModes
	if mt.PasteEnabled() {
		t.Fatal("paste mode should start false")
	}
	mt.Feed([]byte("\x1b[?2004;1000h"))
	if !mt.PasteEnabled() || !mt.Enabled() {
		t.Fatal("expected paste & mouse modes enabled")
	}
	mt.Feed([]byte("\x1bc"))
	if mt.PasteEnabled() || mt.Enabled() {
		t.Fatal("expected RIS reset to clear paste & mouse modes")
	}
}
