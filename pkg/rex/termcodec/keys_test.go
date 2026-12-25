package termcodec

import (
	"encoding/json"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

func TestEncodeKey(t *testing.T) {
	for _, tc := range []struct {
		k    KeyEvent
		want string
	}{
		{KeyEvent{Key: "key_a", Text: "a"}, "a"},
		{KeyEvent{Key: "key_a", Mods: "ctrl", Text: "a"}, "\x01"},
		{KeyEvent{Key: "key_a", Mods: "ctrl+alt", Text: "a"}, "\x1b\x01"},
		{KeyEvent{Key: "key_a", Mods: "alt", Text: "a"}, "\x1ba"},
		{KeyEvent{Key: "key_a", Mods: "alt", ConsumedMods: "alt", Text: "å"}, "å"},
		{KeyEvent{Key: "key_c", Mods: "ctrl+shift", Text: "C", UnshiftedCodepoint: 'c'}, "\x03"},
		{KeyEvent{Key: "key_z", Mods: "ctrl"}, "\x1a"},
		{KeyEvent{Key: "digit_2", Mods: "ctrl"}, "\x00"},
		{KeyEvent{Key: "bracket_left", Mods: "ctrl", Text: "["}, "\x1b"},
		{KeyEvent{Key: "slash", Mods: "ctrl", Text: "/"}, "\x1f"},
		{KeyEvent{Key: "semicolon", Mods: "ctrl", Text: ";"}, ";"},
		{KeyEvent{Key: "key_a", Mods: "super", Text: "a"}, ""},
		{KeyEvent{Key: "key_a", Action: "release", Text: "a"}, ""},
		{KeyEvent{Key: "key_a", Composing: true, Text: "a"}, ""},
		{KeyEvent{Key: "unidentified"}, ""},
		{KeyEvent{Key: "x", Mods: "ctrl", Text: "ab"}, ""},
		{KeyEvent{Key: "enter"}, "\r"},
		{KeyEvent{Key: "numpad_enter", Mods: "alt"}, "\x1b\r"},
		{KeyEvent{Key: "tab", Text: "\t"}, "\t"},
		{KeyEvent{Key: "tab", Mods: "shift", Text: "\t"}, "\x1b[Z"},
		{KeyEvent{Key: "tab", Mods: "alt"}, "\x1b\t"},
		{KeyEvent{Key: "backspace"}, "\x7f"},
		{KeyEvent{Key: "backspace", Mods: "ctrl"}, "\x08"},
		{KeyEvent{Key: "backspace", Mods: "alt"}, "\x1b\x7f"},
		{KeyEvent{Key: "escape", Mods: "ctrl"}, "\x1b"},
		{KeyEvent{Key: "space", Text: " "}, " "},
		{KeyEvent{Key: "space", Mods: "ctrl"}, "\x00"},
		{KeyEvent{Key: "space", Mods: "alt"}, "\x1b "},
		{KeyEvent{Key: "arrow_up"}, "\x1b[A"},
		{KeyEvent{Key: "arrow_up", Mods: "shift"}, "\x1b[1;2A"},
		{KeyEvent{Key: "arrow_left", Mods: "ctrl+alt"}, "\x1b[1;7D"},
		{KeyEvent{Key: "end", Mods: "shift+alt+ctrl"}, "\x1b[1;8F"},
		{KeyEvent{Key: "home"}, "\x1b[H"},
		{KeyEvent{Key: "delete"}, "\x1b[3~"},
		{KeyEvent{Key: "page_down", Mods: "ctrl"}, "\x1b[6;5~"},
		{KeyEvent{Key: "insert"}, "\x1b[2~"},
		{KeyEvent{Key: "f1"}, "\x1bOP"},
		{KeyEvent{Key: "f1", Mods: "shift"}, "\x1b[1;2P"},
		{KeyEvent{Key: "f4"}, "\x1bOS"},
		{KeyEvent{Key: "f5"}, "\x1b[15~"},
		{KeyEvent{Key: "f12", Mods: "alt"}, "\x1b[24;3~"},
	} {
		if got := string(EncodeKey(tc.k)); got != tc.want {
			t.Errorf("EncodeKey(%+v) = %q, want %q", tc.k, got, tc.want)
		}
	}
}

func TestEncodeKeyChord(t *testing.T) {
	for chord, want := range map[string]string{
		"ctrl+b":           "\x02",
		"  ctrl+c  ":       "\x03",
		"Control+Option+a": "\x1b\x01",
		"alt+x":            "\x1bx",
		"shift+a":          "A",
		"shift+key_q":      "Q",
		"esc":              "\x1b",
		"Return":           "\r",
		"bs":               "\x7f",
		"up":               "\x1b[A",
		"shift+up":         "\x1b[1;2A",
		"del":              "\x1b[3~",
		"ctrl+arrow_right": "\x1b[1;5C",
		"+":                "+",
		"ctrl++":           "+",
		"cmd+c":            "",
		"ctrl+":            "",
		"":                 "",
	} {
		if got := string(EncodeKeyChord(chord)); got != want {
			t.Errorf("EncodeKeyChord(%q) = %q, want %q", chord, got, want)
		}
	}
}

func TestKeyEventFromAPIAndParseKeyEvent(t *testing.T) {
	got := KeyEventFromAPI(api.ClientKeyParamsKey{Key: "key_a", Mods: "ctrl", ConsumedMods: "alt", Text: "a", UnshiftedCodepoint: 97, Composing: true, Action: "press"})
	want := KeyEvent{Key: "key_a", Mods: "ctrl", ConsumedMods: "alt", Text: "a", UnshiftedCodepoint: 'a', Composing: true, Action: "press"}
	if got != want {
		t.Errorf("KeyEventFromAPI = %+v, want %+v", got, want)
	}

	// Both flat and nested {"key": {...}} forms parse identically.
	for _, raw := range []string{
		`{"key":"key_c","mods":"ctrl","text":"c"}`,
		`{"key":{"key":"key_c","mods":"ctrl","text":"c"}}`,
	} {
		ev, err := ParseKeyEvent(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("ParseKeyEvent(%s): %v", raw, err)
		}
		if seq := string(EncodeKey(ev)); seq != "\x03" {
			t.Errorf("EncodeKey(%s) = %q, want \\x03", raw, seq)
		}
	}
}

func TestEncodeBlockEvent(t *testing.T) {
	sgr := MouseModeOf(true, true, false, true)
	for _, tc := range []struct {
		ev        api.Event
		bracketed bool
		want      string
		wantCode  string
	}{
		{api.Event{Type: "key", Payload: json.RawMessage(`{"key":"enter"}`)}, false, "\r", ""},
		{api.Event{Type: "paste", Payload: json.RawMessage(`{"text":"hi\u001bthere"}`)}, true, "\x1b[200~hithere\x1b[201~", ""},
		{api.Event{Type: "mouse", Payload: json.RawMessage(`{"action":"press","button":"left","x":4,"y":2}`)}, false, "\x1b[<0;5;3M", ""},
		{api.Event{Type: "wheel", Payload: json.RawMessage(`{"x":2,"y":4,"delta_y":-1,"delta_mode":"line"}`)}, false, "\x1b[<64;3;5M", ""},
		{api.Event{Type: "wheel", Payload: json.RawMessage(`{"delta_y":1,"delta_mode":"furlong"}`)}, false, "", rex.CodeBadRequest},
		{api.Event{Type: "focus", Payload: json.RawMessage(`{"action":"in"}`)}, false, "", ""},
		{api.Event{Type: "unknown"}, false, "", rex.CodeBadRequest},
	} {
		got, err := EncodeBlockEvent(tc.ev, sgr, tc.bracketed)
		if tc.wantCode != "" {
			if !rex.IsErrorCode(err, tc.wantCode) {
				t.Errorf("EncodeBlockEvent(%+v) err = %v; want %s", tc.ev, err, tc.wantCode)
			}
			continue
		}
		if err != nil || string(got) != tc.want {
			t.Errorf("EncodeBlockEvent(%+v) = %q, %v; want %q", tc.ev, got, err, tc.want)
		}
	}

	// FocusEvent accepts both action ("in"/"out") and legacy focused bool.
	if f, err := ParseFocusEvent(json.RawMessage(`{"action":"in"}`)); err != nil || !f.IsFocused() {
		t.Errorf("ParseFocusEvent(action=in) = %+v, %v", f, err)
	}
	if f, err := ParseFocusEvent(json.RawMessage(`{"focused":false}`)); err != nil || f.IsFocused() {
		t.Errorf("ParseFocusEvent(focused=false) = %+v, %v", f, err)
	}
}
