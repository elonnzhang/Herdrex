package termcodec

import (
	"encoding/json"
	"testing"
)

func TestParseMouseCoordsAndButtons(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		col, row int
	}{
		{`{"x":4,"y":2}`, 5, 3},
		{`{"column":0,"row":9}`, 1, 10},
		{`{"col":7}`, 8, 1},
		{`{"x":1,"column":9}`, 2, 1},
		{`{}`, 1, 1},
		{`{"x":-5,"y":-1}`, 1, 1},
	} {
		ev, err := ParseMouseEvent(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("ParseMouseEvent(%s): %v", tc.raw, err)
		}
		if col, row := mouseCoords(ev.X, ev.Y); col != tc.col || row != tc.row {
			t.Errorf("mouseCoords(%s) = %d,%d, want %d,%d", tc.raw, col, row, tc.col, tc.row)
		}
	}

	for _, tc := range []struct {
		raw  string
		btn  int
		held bool
	}{
		{`{"buttons":{"middle":true}}`, 1, true},
		{`{"buttons":{"left":false},"button":"right"}`, 2, true},
		{`{"buttons":["right"]}`, 2, true},
		{`{"buttons":"left+right"}`, 0, true},
		{`{"button":"middle"}`, 1, true},
		{`{}`, 0, false},
	} {
		ev, err := ParseMouseEvent(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("ParseMouseEvent(%s): %v", tc.raw, err)
		}
		if btn, held := motionDragButton(ev); btn != tc.btn || held != tc.held {
			t.Errorf("motionDragButton(%s) = %d,%v, want %d,%v", tc.raw, btn, held, tc.btn, tc.held)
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

func TestEncodeMouse(t *testing.T) {
	for _, tc := range []struct {
		e    MouseEvent
		want string
	}{
		{MouseEvent{Action: "press", Button: "left", X: 4, Y: 2}, "\x1b[<0;5;3M"},
		{MouseEvent{Action: "down", Button: "left", Mods: "shift", X: 4, Y: 2}, "\x1b[<4;5;3M"},
		{MouseEvent{Action: "release", Button: "right", X: 4, Y: 2}, "\x1b[<2;5;3m"},
		{MouseEvent{Action: "down", Button: "wheel_down"}, "\x1b[<65;1;1M"},
		{MouseEvent{Action: "up", Button: "wheel_up"}, ""},
		{MouseEvent{Action: "drag", Button: "middle", X: 1, Y: 1}, "\x1b[<33;2;2M"},
		{MouseEvent{Action: "drag", X: 1, Y: 1}, "\x1b[<32;2;2M"},
		{MouseEvent{Action: "drag", Button: "seven"}, ""},
		{MouseEvent{Action: "press", Button: "foo"}, ""},
		{MouseEvent{Action: "scroll", Button: "left"}, ""},
		{MouseEvent{Action: "motion", Buttons: []string{"right"}, X: 1, Y: 1}, "\x1b[<34;2;2M"},
		{MouseEvent{Action: "motion", Buttons: []string{"middle"}, X: 1, Y: 1}, "\x1b[<33;2;2M"},
		{MouseEvent{Action: "motion", X: 1, Y: 1}, "\x1b[<35;2;2M"},
		{MouseEvent{Action: "move", Mods: "ctrl", X: 1, Y: 1}, "\x1b[<51;2;2M"},
	} {
		if got := string(EncodeMouse(tc.e)); got != tc.want {
			t.Errorf("EncodeMouse(%+v) = %q, want %q", tc.e, got, tc.want)
		}
	}
}

func TestEncodeWheel(t *testing.T) {
	for _, tc := range []struct {
		e    WheelEvent
		want string
	}{
		{WheelEvent{X: 3, Y: 10}, ""},
		{WheelEvent{X: 2, Y: 4, DeltaY: -1, DeltaMode: "line"}, "\x1b[<64;3;5M"},
		{WheelEvent{DeltaY: 3, DeltaMode: "pages"}, "\x1b[<65;1;1M"},
		{WheelEvent{DeltaX: -2}, "\x1b[<66;1;1M"},
		{WheelEvent{DeltaX: 2, Mods: "alt"}, "\x1b[<75;1;1M"},
		{WheelEvent{DeltaX: 5, DeltaY: -1}, "\x1b[<64;1;1M"},
	} {
		got, err := EncodeWheel(tc.e)
		if err != nil || string(got) != tc.want {
			t.Errorf("EncodeWheel(%+v) = %q, %v, want %q", tc.e, got, err, tc.want)
		}
	}
	if _, err := EncodeWheel(WheelEvent{DeltaY: 1, DeltaMode: "furlong"}); err == nil {
		t.Error("unknown delta_mode: no error")
	}
}

func TestMouseModeEncoding(t *testing.T) {
	press := EncodeMouse(MouseEvent{Action: "down", Button: "left", X: 4, Y: 2})
	hover := EncodeMouse(MouseEvent{Action: "move", X: 4, Y: 2})
	drag := EncodeMouse(MouseEvent{Action: "drag", Button: "left", X: 4, Y: 2})
	release := EncodeMouse(MouseEvent{Action: "up", Button: "left", X: 4, Y: 2})
	far := EncodeMouse(MouseEvent{Action: "down", Button: "left", X: 300, Y: 2})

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
