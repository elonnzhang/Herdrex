package backend

import "testing"

func TestBindReservesUnseenDeterministicID(t *testing.T) {
	const id = "block:e65cdde0-9455-53fe-9f6f-360fd834d070" // w1 on this host
	ids := NewIDs("/tmp/a/herdr.sock")
	if ids.Bind("block", "w2", id) {
		t.Error("w2 bound w1's id before w1 appeared")
	}
	if !ids.Bind("block", "w1", id) {
		t.Error("w1 cannot bind its own id")
	}
	if got, ok := ids.Native(id); !ok || got != "w1" {
		t.Errorf("Native(%s) = (%q, %v), want (w1, true)", id, got, ok)
	}
}
