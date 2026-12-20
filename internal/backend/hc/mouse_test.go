package hc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

// The reports native Rex sent a program, in raw mode, for a hover at x 2,
// a left drag at x 3, and a left press and release at x 4 and 5, all at y 1:
// the mode set last decides, and resetting any of 1000, 1002 and 1003 turns
// reporting off.
func TestMouseModesAsNativeRex(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	t.Cleanup(b.Close)
	addr := fs.AddTerminal(hcctl.Terminal{CWD: "/tmp"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sid, bid := b.IDs.Rex("session", b.snapshot().SessOf[addr]), b.IDs.Rex("block", addr)
	send := func(p map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(p)
		if err := b.BlockEvent(t.Context(), nil, &backend.BlockEventParams{SessionID: sid, BlockID: bid, Event: backend.Event{Type: "mouse", Payload: raw}}); err != nil {
			t.Fatal(err)
		}
	}
	events := func() {
		send(map[string]any{"action": "motion", "x": 2, "y": 1})
		send(map[string]any{"action": "motion", "x": 3, "y": 1, "buttons": map[string]any{"left": true}})
		send(map[string]any{"action": "press", "button": "left", "x": 4, "y": 1})
		send(map[string]any{"action": "release", "button": "left", "x": 5, "y": 1})
	}
	events() // starts the hub; no mode is on
	h := b.hub(addr)
	all := "\x1b[<35;3;2M\x1b[<32;4;2M\x1b[<0;5;2M\x1b[<0;6;2m"
	want := ""
	for _, tc := range []struct{ out, reports string }{
		{"\x1b[?1006h\x1b[?1003h\x1b[?1000h", "\x1b[<0;5;2M\x1b[<0;6;2m"},
		{"\x1b[?1000l", ""},
		{"\x1b[?1000h\x1b[?1003h", all},
		{"\x1b[?1003l", ""},
		{"\x1b[?1003h\x1b[?1002l", ""},
		{"\x1b[?1003;1000h", "\x1b[<0;5;2M\x1b[<0;6;2m"},
	} {
		fs.WriteOutput(addr, []byte(tc.out+"\x1b[?2004h"))
		if !hcctl.DrainUntil(time.Second, h.reportsBracketedPaste) {
			t.Fatalf("%q: the hub did not read the output", tc.out)
		}
		events()
		want += tc.reports
		if !hcctl.DrainUntil(time.Second, func() bool { return string(fs.Input(addr)) == want }) {
			t.Fatalf("after %q: input %q, want %q", tc.out, fs.Input(addr), want)
		}
		fs.WriteOutput(addr, []byte("\x1b[?2004l"))
		if !hcctl.DrainUntil(time.Second, func() bool { return !h.reportsBracketedPaste() }) {
			t.Fatal("the hub did not read the output")
		}
	}
}
