package hcbridge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/hc"
)

func TestResolveTopologyFourLevels(t *testing.T) {
	// Set up a temporary local git repo with a nested subdirectory.
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "myrepo")
	sub := filepath.Join(repo, "cmd", "api")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	machines := []hc.Machine{
		{Name: "gpu-node", Connected: true},
		{Name: "sandbox", Connected: true, Temporary: true},
	}
	terms := []hc.Terminal{
		// Root terminal in repo subdir -> grouped into "myrepo".
		{ID: "t1", Address: "t1", Name: "lead", CWD: sub, State: "live", Foreground: &hc.Foreground{PID: 10, Name: "claude", CWD: "/tmp"}},
		// Direct child of t1.
		{ID: "t2", Address: "t2", Name: "worker", CWD: sub, Parent: "t1", State: "live"},
		// Grandchild of t1 -> flattened into t1's window with "worker > test" label!
		{ID: "t3", Address: "t3", Name: "test", CWD: sub, Parent: "t2", State: "live"},
		// Orphan whose parent t99 is finished -> promoted to its own root Window in myrepo!
		{ID: "t4", Address: "t4", Name: "orphan", CWD: repo, Parent: "t99", State: "live"},
		// Remote terminal on gpu-node -> "@gpu-node/train" in unified mode.
		{ID: "t8", Address: "gpu-node/t8", Host: "gpu-node", Name: "trainer", CWD: "/srv/train", State: "live"},
		// Terminal on temporary sandbox machine -> excluded in unified mode.
		{ID: "t9", Address: "sandbox/t9", Host: "sandbox", CWD: "/tmp/s", State: "live"},
	}

	gc := newGitCache()
	w := Resolve(terms, machines, "", tmp, gc)

	if len(w.Sessions) != 2 {
		t.Fatalf("sessions = %d (%+v), want 2 (myrepo and @gpu-node/train)", len(w.Sessions), w.Sessions)
	}
	if w.Sessions[0].Label != "myrepo" {
		t.Fatalf("session[0].Label = %q, want myrepo", w.Sessions[0].Label)
	}
	if w.Sessions[1].Label != "@gpu-node/train" {
		t.Fatalf("session[1].Label = %q, want @gpu-node/train", w.Sessions[1].Label)
	}
	if w.ByAddr["sandbox/t9"] != nil {
		t.Fatal("temporary sandbox terminal should be filtered out in unified mode")
	}

	// Verify myrepo has 2 windows: t1 (with flattened t1, t2, t3) and promoted orphan t4.
	myrepo := w.Sessions[0]
	if len(myrepo.Windows) != 2 {
		t.Fatalf("myrepo windows = %d, want 2", len(myrepo.Windows))
	}
	win1 := myrepo.Windows[0]
	if len(win1.Blocks) != 3 {
		t.Fatalf("win1 blocks = %d, want 3 (t1, t2, t3)", len(win1.Blocks))
	}
	if win1.Blocks[2].Addr != "t3" || win1.Blocks[2].Label != "worker > test" || win1.Blocks[2].Depth != 2 {
		t.Fatalf("grandchild block = %+v, want addr=t3 label='worker > test' depth=2", win1.Blocks[2])
	}
	win2 := myrepo.Windows[1]
	if len(win2.Blocks) != 1 || win2.Blocks[0].Addr != "t4" {
		t.Fatalf("orphan window = %+v, want [t4]", win2.Blocks)
	}

	// Verify changing Foreground.CWD (cd) does NOT change session key!
	beforeKey := w.SessOf["t1"]
	terms[0].Foreground.CWD = "/etc"
	w2 := Resolve(terms, machines, "", tmp, gc)
	if w2.SessOf["t1"] != beforeKey {
		t.Fatalf("session key drifted after foreground cd: %q -> %q", beforeKey, w2.SessOf["t1"])
	}

	// Verify scoped multi-host mode ("gpu-node") drops the @gpu-node/ prefix.
	wg := Resolve(terms, machines, "gpu-node", tmp, gc)
	if len(wg.Sessions) != 1 || wg.Sessions[0].Label != "train" {
		t.Fatalf("gpu-node scoped sessions = %+v, want single 'train'", wg.Sessions)
	}
}

func TestLayoutMasterStackAndStickyRatios(t *testing.T) {
	ws := &windowState{}
	win := &ResolvedWindow{
		Key:     "\x00root:t1",
		Primary: "t1",
		Blocks: []ResolvedBlock{
			{Addr: "t1"},
			{Addr: "t2"},
			{Addr: "t3"},
		},
	}
	ws.reconcile(win)
	if ws.Tree == nil || ws.Tree.Direction != "horizontal" || ws.Tree.Before.Addr != "t1" {
		t.Fatalf("expected master t1 on left of horizontal split, got %+v", ws.Tree)
	}
	if ws.Tree.After == nil || ws.Tree.After.Direction != "vertical" {
		t.Fatalf("expected t2/t3 stacked vertically on right, got %+v", ws.Tree.After)
	}
	// Resize master split to 0.7 and verify subsequent reconcile keeps 0.7!
	if !resizeSplit(ws.Tree, "horizontal", "t1", "t2", 0.7) {
		t.Fatal("resizeSplit failed")
	}
	ws.reconcile(win)
	if ws.Tree.Ratio != 0.7 {
		t.Fatalf("custom split ratio lost on reconcile: got %v, want 0.7", ws.Tree.Ratio)
	}
}
