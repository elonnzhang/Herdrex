package backend

import (
	"maps"
	"testing"
)

func TestEncodeRexKey(t *testing.T) {
	for _, tc := range []struct {
		k    P
		want string
	}{
		{P{"key": "key_a", "text": "a"}, "a"},
		{P{"key": "key_a", "mods": "ctrl", "text": "a"}, "\x01"},
		{P{"key": "key_a", "mods": "ctrl+alt", "text": "a"}, "\x1b\x01"},
		{P{"key": "key_a", "mods": "alt", "text": "a"}, "\x1ba"},
		{P{"key": "key_a", "mods": "alt", "consumed_mods": "alt", "text": "å"}, "å"},
		{P{"key": "key_c", "mods": "ctrl+shift", "text": "C", "unshifted_codepoint": 99.0}, "\x03"},
		{P{"key": "key_z", "mods": "ctrl"}, "\x1a"},
		{P{"key": "digit_2", "mods": "ctrl"}, "\x00"},
		{P{"key": "bracket_left", "mods": "ctrl", "text": "["}, "\x1b"},
		{P{"key": "slash", "mods": "ctrl", "text": "/"}, "\x1f"},
		{P{"key": "semicolon", "mods": "ctrl", "text": ";"}, ";"},
		{P{"key": "key_a", "mods": "super", "text": "a"}, ""},
		{P{"key": "key_a", "action": "release", "text": "a"}, ""},
		{P{"key": "key_a", "composing": true, "text": "a"}, ""},
		{P{"key": "unidentified"}, ""},
		{P{"key": "x", "mods": "ctrl", "text": "ab"}, ""},
		{P{"key": "enter"}, "\r"},
		{P{"key": "numpad_enter", "mods": "alt"}, "\x1b\r"},
		{P{"key": "tab", "text": "\t"}, "\t"},
		{P{"key": "tab", "mods": "shift", "text": "\t"}, "\x1b[Z"},
		{P{"key": "tab", "mods": "alt"}, "\x1b\t"},
		{P{"key": "backspace"}, "\x7f"},
		{P{"key": "backspace", "mods": "ctrl"}, "\x08"},
		{P{"key": "backspace", "mods": "alt"}, "\x1b\x7f"},
		{P{"key": "escape", "mods": "ctrl"}, "\x1b"},
		{P{"key": "space", "text": " "}, " "},
		{P{"key": "space", "mods": "ctrl"}, "\x00"},
		{P{"key": "space", "mods": "alt"}, "\x1b "},
		{P{"key": "arrow_up"}, "\x1b[A"},
		{P{"key": "arrow_up", "mods": "shift"}, "\x1b[1;2A"},
		{P{"key": "arrow_left", "mods": "ctrl+alt"}, "\x1b[1;7D"},
		{P{"key": "end", "mods": "shift+alt+ctrl"}, "\x1b[1;8F"},
		{P{"key": "home"}, "\x1b[H"},
		{P{"key": "delete"}, "\x1b[3~"},
		{P{"key": "page_down", "mods": "ctrl"}, "\x1b[6;5~"},
		{P{"key": "insert"}, "\x1b[2~"},
		{P{"key": "f1"}, "\x1bOP"},
		{P{"key": "f1", "mods": "shift"}, "\x1b[1;2P"},
		{P{"key": "f4"}, "\x1bOS"},
		{P{"key": "f5"}, "\x1b[15~"},
		{P{"key": "f12", "mods": "alt"}, "\x1b[24;3~"},
	} {
		if got := string(EncodeRexKey(tc.k)); got != tc.want {
			t.Errorf("EncodeRexKey(%v) = %q, want %q", tc.k, got, tc.want)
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

func TestKeyParams(t *testing.T) {
	got := KeyParams(Key{Key: "key_a", Mods: "ctrl", ConsumedMods: "alt", Text: "a", UnshiftedCodepoint: 97, Composing: true, Action: "press"})
	want := P{"key": "key_a", "mods": "ctrl", "consumed_mods": "alt", "text": "a", "unshifted_codepoint": 97.0, "composing": true, "action": "press"}
	if !maps.Equal(got, want) {
		t.Errorf("KeyParams = %v, want %v", got, want)
	}
}
