package backend

import "testing"

func TestStatusAttention(t *testing.T) {
	for s, want := range map[string]string{"blocked": "needs attention", "done": "finished", "working": "", "": ""} {
		if got := StatusAttention(s); got != want {
			t.Errorf("StatusAttention(%q) = %q, want %q", s, got, want)
		}
	}
}
