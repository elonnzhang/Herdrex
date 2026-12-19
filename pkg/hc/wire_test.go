package hc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"testing"
)

func TestWireRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	frames := []Frame{
		{Channel: 0, Kind: KindData, Payload: []byte(`{"jsonrpc":"2.0","id":1}`)},
		{Channel: 7, Kind: KindCredit, Payload: EncodeCredit(1 << 20)},
		{Channel: 7, Kind: KindResize, Payload: EncodeResize(120, 40)},
		{Channel: 7, Kind: KindFocus, Payload: EncodeFocus(true)},
		{Channel: 7, Kind: KindFacts, Payload: []byte(`{"fg":"#ffffff"}`)},
		{Channel: 7, Kind: KindAutomaticInput, Payload: []byte("\x1b[?1;2c")},
		{Channel: 7, Kind: KindClose, Payload: nil},
	}
	for _, f := range frames {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatalf("WriteFrame(%+v): %v", f, err)
		}
	}
	for i, want := range frames {
		got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("ReadFrame[%d]: %v", i, err)
		}
		if got.Channel != want.Channel || got.Kind != want.Kind || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("frame[%d] = %+v, want %+v", i, got, want)
		}
	}
	if cols, rows, ok := DecodeResize(EncodeResize(132, 43)); !ok || cols != 132 || rows != 43 {
		t.Fatalf("DecodeResize = (%d,%d,%v)", cols, rows, ok)
	}
	if n, ok := DecodeCredit(EncodeCredit(524288)); !ok || n != 524288 {
		t.Fatalf("DecodeCredit = (%d,%v)", n, ok)
	}
}

func TestLabelsAndStatusUnmarshal(t *testing.T) {
	var tObj Terminal
	if err := json.Unmarshal([]byte(`{
		"id":"t7","address":"vps/t7",
		"labels":{"rex.session":"api","herdr.space":"sp1"},
		"status":"working"
	}`), &tObj); err != nil {
		t.Fatal(err)
	}
	if tObj.MachineName() != "vps" || tObj.LocalID() != "t7" {
		t.Fatalf("machine=%q local=%q", tObj.MachineName(), tObj.LocalID())
	}
	if tObj.Labels["rex.session"] != "api" || tObj.Labels["herdr.space"] != "sp1" || tObj.Status.State != "working" {
		t.Fatalf("unexpected parsed terminal: %+v", tObj)
	}

	var tArr Terminal
	if err := json.Unmarshal([]byte(`{
		"id":"t2","address":"t2",
		"labels":["rex.session=web","rex.window=w1"],
		"status":{"word":"blocked"}
	}`), &tArr); err != nil {
		t.Fatal(err)
	}
	if tArr.Labels["rex.session"] != "web" || tArr.Labels["rex.window"] != "w1" || tArr.Status.State != "blocked" {
		t.Fatalf("unexpected array-label terminal: %+v", tArr)
	}
}

func TestReadFrameRejectsOversizedUint32(t *testing.T) {
	for _, n := range []uint32{MaxFrame + 1, 0x80000001, 0xffffffff} {
		var hdr [HeaderSize]byte
		binary.LittleEndian.PutUint32(hdr[0:4], 1)
		hdr[4] = KindData
		binary.LittleEndian.PutUint32(hdr[5:9], n)
		_, err := ReadFrame(bytes.NewReader(hdr[:]))
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("ReadFrame(len=0x%x): err=%v, want ErrFrameTooLarge", n, err)
		}
	}
}

// hc 0.1.23 reports a terminal's status as an object, as hc get --json
// printed it for Claude Code 2.1.353 at its folder trust prompt.
func TestStatusObjectUnmarshal(t *testing.T) {
	var term Terminal
	if err := json.Unmarshal([]byte(`{"address":"t1","status":{"app":"claude-code","kind":"permission","msg":"trust this folder","state":"blocked"}}`), &term); err != nil {
		t.Fatal(err)
	}
	want := Status{State: "blocked", App: "claude-code", Kind: "permission", Msg: "trust this folder"}
	if term.Status != want {
		t.Fatalf("status = %+v, want %+v", term.Status, want)
	}
	// It goes back out the same way, so the fake server serves it as hc does.
	b, err := json.Marshal(term.Status)
	if err != nil {
		t.Fatal(err)
	}
	var again Status
	if err := json.Unmarshal(b, &again); err != nil || again != want {
		t.Fatalf("round trip %s = %+v, %v", b, again, err)
	}
	if b, _ := json.Marshal(Status{}); string(b) != "null" {
		t.Errorf("no status marshals as %s, want null", b)
	}
}
