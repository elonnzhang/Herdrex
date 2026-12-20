package backend

import (
	"errors"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

func TestParseTargetKinds(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want []string
		err  string
	}{
		{[]any{"block", "window"}, []string{"block", "window"}, ""},
		{[]any{"client"}, []string{"client"}, ""},
		{nil, nil, "target requests require at least one kind"},
		{[]any{}, nil, "target requests require at least one kind"},
		{[]any{"pane"}, nil, "target requests support sessions, windows, blocks, and clients only"},
		{[]any{3.0}, nil, "target requests support sessions, windows, blocks, and clients only"},
		{[]any{"block", "block"}, nil, `kinds[1] duplicates "block"`},
		{[]any{"client", "session"}, nil, "client targets cannot be resolved together with sessions, windows, or blocks"},
	} {
		got, err := ParseTargetKinds(tc.in)
		if msg := errMessage(t, err); msg != tc.err || !slices.Equal(got, tc.want) {
			t.Errorf("ParseTargetKinds(%v) = %v, %q, want %v, %q", tc.in, got, msg, tc.want, tc.err)
		}
	}
}

func TestValidateTargetScope(t *testing.T) {
	for _, tc := range []struct {
		p     P
		kinds []string
		want  P
		err   string
	}{
		{P{}, []string{"block"}, nil, ""},
		{P{"scope": nil}, []string{"session"}, nil, ""},
		{P{"scope": map[string]any{"session": "s1", "window": "w"}}, []string{"block"}, P{"session": "s1", "window": "w"}, ""},
		{P{"scope": "s1"}, []string{"block"}, nil, "scope must be an object"},
		{P{"scope": map[string]any{}}, []string{"session"}, nil, "session target requests do not accept a scope"},
		{P{"scope": map[string]any{"window": "w"}}, []string{"window"}, nil, "window target requests do not accept a window scope"},
		{P{"scope": map[string]any{"window": "w"}}, []string{"block", "window"}, nil, "window target requests do not accept a window scope"},
		{P{"scope": map[string]any{"session": "a\x07"}}, []string{"block"}, nil, `scope.session: target "a\a" contains a control character`},
	} {
		got, err := ValidateTargetScope(tc.p, tc.kinds)
		if msg := errMessage(t, err); msg != tc.err || len(got) != len(tc.want) || got.Str("session") != tc.want.Str("session") || got.Str("window") != tc.want.Str("window") {
			t.Errorf("ValidateTargetScope(%v, %v) = %v, %q, want %v, %q", tc.p, tc.kinds, got, msg, tc.want, tc.err)
		}
	}
}

func TestCanonicalFullID(t *testing.T) {
	for q, want := range map[string][2]string{
		"block:6F9619FF-8B86-D011-B42D-00C04FC964FF":    {"block", "block:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"Session:6f9619ff8b86d011b42d00c04fc964ff":      {"session", "session:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"client:{6f9619ff-8b86-d011-b42d-00c04fc964ff}": {"client", "client:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"window:nope": {"", ""},
		"pane:6f9619ff-8b86-d011-b42d-00c04fc964ff": {"", ""},
		"6f9619ff": {"", ""},
	} {
		if kind, canon := CanonicalFullID(q); kind != want[0] || canon != want[1] {
			t.Errorf("CanonicalFullID(%q) = %q, %q, want %q, %q", q, kind, canon, want[0], want[1])
		}
	}
}

func TestTargetIDText(t *testing.T) {
	for s, want := range map[string]bool{"": false, "0aF9": true, "0g": false, "-": false} {
		if got := IsHexStr(s); got != want {
			t.Errorf("IsHexStr(%q) = %v, want %v", s, got, want)
		}
	}
	for id, want := range map[string]string{"6f9619ff-8b86-d011-b42d-00C04FC964FF": "c964ff", "ab-c": "abc", "": ""} {
		if got := ShortID6(id); got != want {
			t.Errorf("ShortID6(%q) = %q, want %q", id, got, want)
		}
	}
	for s, want := range map[string]bool{"ok name": false, "tab\t": true, "del\x7f": true, "中文": false, "\u0085": false} {
		if got := HasControlRune(s); got != want {
			t.Errorf("HasControlRune(%q) = %v, want %v", s, got, want)
		}
	}
}

// errMessage is the message of a Rex bad_request error, or "" for nil.
func errMessage(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	var re *rex.Error
	if !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("err = %v, want a bad_request (400)", err)
	}
	return re.Message
}
