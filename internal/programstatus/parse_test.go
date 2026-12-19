package programstatus

import "testing"

// The payloads are what Claude Code 2.1.353, pi 1.10.0 and mo (Mole) wrote
// after "ESC ] 7501 ;" in a terminal that answered the query as Rex does.
func TestParse(t *testing.T) {
	for _, c := range []struct {
		payload string
		want    Report
		ok      bool
	}{
		{"state=blocked:app=claude-code:kind=permission:msg=dHJ1c3QgdGhpcyBmb2xkZXI=",
			Report{State: StateBlocked, Kind: KindPermission, App: "claude-code", Message: "trust this folder"}, true},
		{"state=idle:app=pi", Report{State: StateIdle, App: "pi"}, true},
		{"state=working:app=mole", Report{State: StateWorking, App: "mole"}, true},
		{"state=clear:app=pi", Report{State: StateClear, App: "pi"}, true},
		{"state=working:title=YnVpbGQ=", Report{State: StateWorking, Title: "build"}, true},
		// A bare state word, as earlier herdrex tmux bridges took it.
		{"working", Report{State: StateWorking}, true},
		{" done ", Report{State: StateDone}, true},
		// A query, not a report.
		{"?", Report{}, false},
		{"?:states=idle,working", Report{}, false},
		{"state=sleeping:app=x", Report{}, false},
		{"app=x", Report{}, false},
		// kind only goes with blocked; msg must be base64.
		{"state=idle:kind=permission", Report{}, false},
		{"state=idle:msg=not*base64", Report{}, false},
		{"state=idle:app=bad/app", Report{}, false},
		// A record of its own (id) is not the root record.
		{"state=working:id=build", Report{}, false},
		// Unknown keys are left out, as Rex leaves them.
		{"state=working:app=cargo:future=1", Report{State: StateWorking, App: "cargo"}, true},
	} {
		got, ok := Parse(c.payload)
		if ok != c.ok || got != c.want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v, %v", c.payload, got, ok, c.want, c.ok)
		}
	}
}

func TestParseReadsEncode(t *testing.T) {
	in := Report{State: StateBlocked, Kind: KindQuestion, App: "herdrex", Title: "bridge", Message: "pick one"}
	s, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	payload := s[len("\x1b]7501;") : len(s)-len("\x1b\\")]
	if got, ok := Parse(payload); !ok || got != in {
		t.Fatalf("Parse(Encode(%+v)) = %+v, %v", in, got, ok)
	}
}
