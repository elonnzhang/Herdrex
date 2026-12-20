package backend

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

// The block events backends can send are exactly those terminal_creator.json
// lists, which block_creator.list and describe_block report. Only the
// generated payload types are block events, so a backend cannot send one
// the creator leaves out, and this test fails when the generated types and
// the creator part.
func TestBlockEventsMatchTheCreator(t *testing.T) {
	var c struct {
		API struct {
			Events map[string]json.RawMessage `json:"events"`
		} `json:"api"`
	}
	if err := json.Unmarshal(terminalCreator, &c); err != nil {
		t.Fatal(err)
	}
	listed := slices.Sorted(maps.Keys(c.API.Events))
	payloads := []BlockEventPayload{Bell{}, ChildExited{}, ClipboardWritten{}, DesktopNotification{},
		ProcessChanged{}, ProgramStatusChanged{}, ProgramStatusRemoved{}, PwdChanged{},
		SelectionCopied{}, SizeChanged{}, TitleChanged{}}
	var typed []string
	for _, p := range payloads {
		typed = append(typed, p.blockEventName())
	}
	slices.Sort(typed)
	if !slices.Equal(listed, typed) {
		t.Errorf("terminal_creator.json lists %v, the payload types name %v; rerun tools/apidoc/gogen.py", listed, typed)
	}
	if !slices.Equal(listed, BlockEventNames) {
		t.Errorf("terminal_creator.json lists %v, BlockEventNames %v", listed, BlockEventNames)
	}
}

func TestStatusAttention(t *testing.T) {
	for s, want := range map[string]string{"blocked": "needs attention", "done": "finished", "working": "", "": ""} {
		if got := StatusAttention(s); got != want {
			t.Errorf("StatusAttention(%q) = %q, want %q", s, got, want)
		}
	}
}
