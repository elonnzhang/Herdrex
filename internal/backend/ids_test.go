package backend

import "testing"

// Each server is a Rex host of its own: the same native ids on two
// servers give different Rex ids, and the same server always gives the same.
func TestIDsPerHost(t *testing.T) {
	a, again, b := NewIDs("/tmp/a/herdr.sock"), NewIDs("/tmp/a/herdr.sock"), NewIDs("/tmp/b/herdr.sock")
	if a.HostID == b.HostID {
		t.Errorf("host ids are equal: %s", a.HostID)
	}
	for _, kind := range []string{"session", "window", "block"} {
		if x, y := a.Rex(kind, "w1"), b.Rex(kind, "w1"); x == y {
			t.Errorf("%s ids are equal across hosts: %s", kind, x)
		}
		if x, y := a.Rex(kind, "w1"), again.Rex(kind, "w1"); x != y || a.HostID != again.HostID {
			t.Errorf("%s ids changed for the same host: %s, %s", kind, x, y)
		}
	}
}

func TestPublishedIDsStayStable(t *testing.T) {
	ids := NewIDs("/tmp/a/herdr.sock")
	if ids.HostID != "3091f64a-30ac-5d3d-a6dc-a53ecadfab54" {
		t.Fatalf("host ID changed: %s", ids.HostID)
	}
	for kind, want := range map[string]string{
		"session": "session:25807f3c-a44a-5675-8048-cdebff5e4d3a",
		"window":  "window:ce3e456d-b87c-5c15-8d72-1b310f80495c",
		"block":   "block:e65cdde0-9455-53fe-9f6f-360fd834d070",
	} {
		if got := ids.Rex(kind, "w1"); got != want {
			t.Errorf("published %s ID = %s, want %s", kind, got, want)
		}
	}
}
