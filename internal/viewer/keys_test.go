package viewer

import (
	"slices"
	"testing"
)

// Terminal input decodes to the keys the viewer handles, with an escape
// sequence cut at the end kept for the next read.
func TestDecodeKeys(t *testing.T) {
	for _, test := range []struct {
		in   string
		keys []string
		rest string
	}{
		{"q", []string{"q"}, ""},
		{"]\r\x7f", []string{"]", "enter", "backspace"}, ""},
		{"\x1b[A\x1b[B\x1bOH\x1b[F", []string{"up", "down", "home", "end"}, ""},
		{"\x1b[5~\x1b[6~", []string{"page_up", "page_down"}, ""},
		{"\t\x1b[Z", []string{"tab", "shift+tab"}, ""},
		{"\x1bq", []string{"escape", "q"}, ""},
		{"x\x1b", []string{"x"}, "\x1b"},
		{"\x1b[", nil, "\x1b["},
		{"é", []string{"é"}, ""},
		{"\xc3", nil, "\xc3"},
		{"\x03", []string{"ctrl+c"}, ""},
	} {
		keys, rest := decodeKeys([]byte(test.in))
		if !slices.Equal(keys, test.keys) || string(rest) != test.rest {
			t.Errorf("decodeKeys(%q) = %q, %q; want %q, %q", test.in, keys, rest, test.keys, test.rest)
		}
	}
}
