package hc

import (
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

func TestColdRefreshRejectsConflictingRexLabels(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	// The labels came from a previous bridge. Neither owner has been
	// registered on this one when the first terminal's labels are read.
	previous := backend.NewIDs("hc/" + fs.CoreID() + "/all")
	sid := previous.Rex("session", "\x00s:two")
	bid := previous.Rex("block", "t2")
	fs.AddTerminal(hcctl.Terminal{Address: "t1", ID: "t1", Labels: hcctl.Labels{
		"rex.session": "one", "rex.window": "w1", "rex.session_id": sid, "rex.block_id": bid,
	}})
	fs.AddTerminal(hcctl.Terminal{Address: "t2", ID: "t2", Labels: hcctl.Labels{
		"rex.session": "two", "rex.window": "w2",
	}})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.IDs.Rex("session", "\x00s:one") == sid || b.IDs.Rex("session", "\x00s:two") != sid {
		t.Errorf("session label stole %s from session two", sid)
	}
	if b.IDs.Rex("block", "t1") == bid || b.IDs.Rex("block", "t2") != bid {
		t.Errorf("block label stole %s from t2", bid)
	}
}
