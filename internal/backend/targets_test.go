package backend

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
		got, err := parseTargetKinds(tc.in)
		if msg := errMessage(t, err); msg != tc.err || !slices.Equal(got, tc.want) {
			t.Errorf("parseTargetKinds(%v) = %v, %q, want %v, %q", tc.in, got, msg, tc.want, tc.err)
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
		got, err := validateTargetScope(tc.p, tc.kinds)
		if msg := errMessage(t, err); msg != tc.err || len(got) != len(tc.want) || got.Str("session") != tc.want.Str("session") || got.Str("window") != tc.want.Str("window") {
			t.Errorf("validateTargetScope(%v, %v) = %v, %q, want %v, %q", tc.p, tc.kinds, got, msg, tc.want, tc.err)
		}
	}
}

func TestCanonicalFullID(t *testing.T) {
	for q, want := range map[string][2]string{
		"block:6F9619FF-8B86-D011-B42D-00C04FC964FF":    {"block", "block:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"session:6f9619ff8b86d011b42d00c04fc964ff":      {"session", "session:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"Session:6f9619ff-8b86-d011-b42d-00c04fc964ff":  {"", ""}, // native Rex reads the kind in lower case only
		"client:{6f9619ff-8b86-d011-b42d-00c04fc964ff}": {"client", "client:6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		"window:nope": {"", ""},
		"pane:6f9619ff-8b86-d011-b42d-00c04fc964ff": {"", ""},
		"6f9619ff": {"", ""},
	} {
		if kind, canon := canonicalFullID(q); kind != want[0] || canon != want[1] {
			t.Errorf("canonicalFullID(%q) = %q, %q, want %q, %q", q, kind, canon, want[0], want[1])
		}
	}
}

func TestTargetIDText(t *testing.T) {
	for s, want := range map[string]bool{"": false, "0aF9": true, "0g": false, "-": false} {
		if got := isHexStr(s); got != want {
			t.Errorf("isHexStr(%q) = %v, want %v", s, got, want)
		}
	}
	for id, want := range map[string]string{"6f9619ff-8b86-d011-b42d-00C04FC964FF": "c964ff", "ab-c": "abc", "": ""} {
		if got := shortID6(id); got != want {
			t.Errorf("shortID6(%q) = %q, want %q", id, got, want)
		}
	}
	for s, want := range map[string]bool{"ok name": false, "tab\t": true, "del\x7f": true, "中文": false, "\u0085": false} {
		if got := hasControlRune(s); got != want {
			t.Errorf("hasControlRune(%q) = %v, want %v", s, got, want)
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

// The answers below are native Rex's, from a server with these two sessions,
// ids aside.
func nativeTargetModel() (*Model, map[string]string) {
	ids := map[string]string{}
	id := func(name, kind, tail string) string {
		v := kind + ":0000000a-0000-7000-8000-00000000" + tail
		ids[name] = v
		return v
	}
	win := func(name, label, tail, block, blabel, btail string) ModelWindow {
		b := id(block, "block", btail)
		return ModelWindow{View: WindowInfo{WindowID: Ptr(id(name, "window", tail)), Label: Ptr(label)}, Focus: b, Blocks: []ModelBlock{{ID: b, Label: blabel}}}
	}
	m := NewModel([]ModelSession{
		{ID: id("S1", "session", "a001"), Label: "tqone", Windows: []ModelWindow{
			win("W1", "alpha", "b001", "B1", "b1", "c001"), win("W2", "beta", "b002", "B2", "shared", "c002")}},
		{ID: id("S2", "session", "a002"), Label: "tqtwo", Windows: []ModelWindow{
			win("W3", "gamma", "b003", "B3", "b3", "c003"), win("W4", "alpha", "b004", "B4", "shared", "c004")}},
	})
	m.Sessions[0].ActiveWindow = ids["W2"]
	m.Sessions[1].ActiveWindow = ids["W4"]
	ids["stale"] = "block:00000000-0000-7000-8000-000000000001"
	return m, ids
}

func TestResolveTargetsAsNativeRex(t *testing.T) {
	m, ids := nativeTargetModel()
	sub := func(s string) string {
		for k, v := range ids {
			s = strings.ReplaceAll(s, "<"+k+">", v)
		}
		return s
	}
	b1 := `{"kind":"block","session_id":"<S1>","window_id":"<W1>","block_id":"<B1>","label":"b1","where":"window 1 of tqone"}`
	for _, tc := range []struct {
		req  string
		want string
	}{
		{`{"kinds":["block"],"queries":["<S1>","b1","Block:` + strings.TrimPrefix(ids["B1"], "block:") + `"]}`,
			`[{"query":"<S1>","status":"not_found","reason":"\"<S1>\" is a session ID, not a block"},{"query":"b1","status":"resolved","target":` + b1 + `},{"query":"Block:` + strings.TrimPrefix(ids["B1"], "block:") + `","status":"not_found"}]`},
		{`{"kinds":["window","block"],"queries":["nope","+1","<S1>"]}`,
			`[{"query":"nope","status":"not_found","reason":"no window or block matched"},{"query":"+1","status":"not_found","reason":"no window or block matched"},{"query":"<S1>","status":"not_found","reason":"\"<S1>\" is a session ID; expected window or block"}]`},
		{`{"kinds":["window"],"queries":["gamma","window:zz","<B1>"]}`,
			`[{"query":"gamma","status":"resolved","target":{"kind":"window","session_id":"<S2>","window_id":"<W3>","label":"gamma","ordinal":1,"where":"in tqtwo"}},{"query":"window:zz","status":"not_found","reason":"\"window:zz\" is not a valid window ID"},{"query":"<B1>","status":"not_found","reason":"\"<B1>\" is a block ID, not a window"}]`},
		{`{"kinds":["session","window","block"],"queries":["","<B1>","nope"],"context":{"session_id":"<S2>"}}`,
			`[{"query":"","status":"resolved","target":{"kind":"block","session_id":"<S2>","window_id":"<W4>","block_id":"<B4>","label":"shared","where":"window 2"}},{"query":"<B1>","status":"not_found"},{"query":"nope","status":"not_found","reason":"no session, window, or block matched"}]`},
		{`{"kinds":["session"],"queries":["window:abcdef","block:bad","<stale>"]}`,
			`[{"query":"window:abcdef","status":"not_found","reason":"\"window:abcdef\" is a window ID, not a session"},{"query":"block:bad","status":"not_found","reason":"\"block:bad\" is not a valid block ID"},{"query":"<stale>","status":"not_found","reason":"no open block has ID \"<stale>\""}]`},
		{`{"kinds":["window"],"queries":["1"],"scope":{"session":"block:bad"}}`,
			`[{"query":"1","status":"not_found","reason":"session scope: \"block:bad\" is not a valid block ID"}]`},
		{`{"kinds":["window"],"queries":["1"],"scope":{"session":"<stale>"}}`,
			`[{"query":"1","status":"not_found","reason":"session scope: no open block has ID \"<stale>\""}]`},
	} {
		var p TargetResolveParams
		if err := json.Unmarshal([]byte(sub(tc.req)), &p); err != nil {
			t.Fatal(err)
		}
		res, err := ResolveTargets(&p, func() (*Model, error) { return m, nil }, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.req, err)
		}
		got, _ := json.Marshal(res.Results)
		if want := sub(tc.want); string(got) != want {
			t.Errorf("%s\n got %s\nwant %s", tc.req, got, want)
		}
	}
	var p TargetCompleteParams
	_ = json.Unmarshal([]byte(`{"kinds":["window"],"prefix":"al"}`), &p)
	res, err := CompleteTargets(&p, func() (*Model, error) { return m, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(res.Completions)
	want := sub(`[{"value":"alpha","form":"label","target":{"kind":"window","session_id":"<S1>","window_id":"<W1>","label":"alpha","ordinal":1,"where":"in tqone"}},{"value":"alpha","form":"label","target":{"kind":"window","session_id":"<S2>","window_id":"<W4>","label":"alpha","ordinal":2,"where":"in tqtwo"}}]`)
	if string(got) != want {
		t.Errorf("complete al\n got %s\nwant %s", got, want)
	}
}

// Native Rex rejects a context id that is not a full id of its kind before
// it reads anything else of the request.
func TestTargetContextIDs(t *testing.T) {
	m, _ := nativeTargetModel()
	model := func() (*Model, error) { return m, nil }
	for _, tc := range []struct{ req, want string }{
		{`{"kinds":["block"],"queries":[""],"context":{"block_id":"nope"}}`, `netapi: decoding args for "target.resolve": block ID must start with "block:": "nope"`},
		{`{"kinds":["block"],"queries":[""],"context":{"block_id":""}}`, `netapi: decoding args for "target.resolve": block ID must start with "block:": ""`},
		{`{"kinds":["block"],"queries":[""],"context":{"block_id":"block:bad"}}`, `netapi: decoding args for "target.resolve": invalid block ID UUID: invalid UUID length: 3`},
		{`{"kinds":["block"],"queries":[""],"context":{"session_id":"Session:0000000a-0000-7000-8000-00000000a001"}}`, `netapi: decoding args for "target.resolve": session ID must start with "session:": "Session:0000000a-0000-7000-8000-00000000a001"`},
		{`{"kinds":["pane"],"queries":["a\u0007"],"context":{"block_id":"nope"}}`, `netapi: decoding args for "target.resolve": block ID must start with "block:": "nope"`},
		{`{"kinds":["client"],"queries":[""],"context":{"client_id":"nope"}}`, `netapi: decoding args for "target.resolve": client ID must start with "client:": "nope"`},
	} {
		var p TargetResolveParams
		if err := json.Unmarshal([]byte(tc.req), &p); err != nil {
			t.Fatal(err)
		}
		_, err := ResolveTargets(&p, model, nil)
		if msg := errMessage(t, err); msg != tc.want {
			t.Errorf("%s: %q, want %q", tc.req, msg, tc.want)
		}
	}
	var p TargetCompleteParams
	_ = json.Unmarshal([]byte(`{"kinds":["pane"],"prefix":"","context":{"client_id":"client:zz"}}`), &p)
	_, err := CompleteTargets(&p, model, nil)
	if msg, want := errMessage(t, err), `netapi: decoding args for "target.complete": invalid client ID UUID: invalid UUID length: 2`; msg != want {
		t.Errorf("complete: %q, want %q", msg, want)
	}
	var ok TargetResolveParams
	_ = json.Unmarshal([]byte(`{"kinds":["session"],"queries":[""],"context":{"block_id":"block:0000000A-0000-7000-8000-00000000C003"}}`), &ok)
	if res, err := ResolveTargets(&ok, model, nil); err != nil || res.Results[0].Status != "resolved" {
		t.Errorf("upper-case UUID in context: %+v, %v", res, err)
	}
}
