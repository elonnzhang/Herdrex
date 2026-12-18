package tmux

import (
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// sharedWindow starts a fake tmux with one window, whose own window-size is
// smallest, and a Backend that sees a native client on it.
func sharedWindow(t *testing.T) (*tmuxctl.FakeServer, *Backend, tmuxctl.SpawnResult) {
	t.Helper()
	fake := tmuxctl.NewFakeServer()
	res, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.SetOption(t.Context(), "window", res.WindowID, "window-size", "smallest"); err != nil {
		t.Fatal(err)
	}
	b := New(fake, "fake")
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.natives[res.WindowID] = time.Now().Add(-time.Minute)
	return fake, b, res
}

func windowSize(t *testing.T, fake *tmuxctl.FakeServer, win string) (string, [2]int) {
	t.Helper()
	own, err := fake.WindowOption(t.Context(), win, "window-size")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := fake.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range snap.Windows {
		if w.ID == win {
			return own, [2]int{w.Width, w.Height}
		}
	}
	t.Fatalf("no window %s", win)
	return "", [2]int{}
}

func TestSizeGoesToTheSideUsedLast(t *testing.T) {
	fake, b, res := sharedWindow(t)
	win := res.WindowID
	b.rexWant[win] = [2]int{160, 45}

	b.usedByRex(t.Context(), win)
	if own, size := windowSize(t, fake, win); own != "manual" || size != [2]int{160, 45} {
		t.Fatalf("after Rex input: window-size %q, size %v; want manual, 160x45", own, size)
	}

	b.natives[win] = time.Now().Add(time.Second) // a key in the native client
	if !b.arbitrate(t.Context(), win) {
		t.Fatal("arbitrate after a native key changed nothing")
	}
	if own, _ := windowSize(t, fake, win); own != "smallest" {
		t.Fatalf("after a native key: window-size %q, want its own smallest back", own)
	}
	if len(b.holds) != 0 {
		t.Fatalf("holds = %v after the native client took the window", b.holds)
	}

	b.natives[win] = time.Now().Add(-time.Minute)
	b.usedByRex(t.Context(), win)
	b.releaseHolds(t.Context())
	if own, _ := windowSize(t, fake, win); own != "smallest" {
		t.Fatalf("after releaseHolds: window-size %q, want smallest", own)
	}
}

func TestApplyBlockSizeReportsOnlyARealSize(t *testing.T) {
	fake, b, res := sharedWindow(t)
	b.natives[res.WindowID] = time.Now().Add(time.Hour) // the native client was used last
	target := backend.BlockTarget{SessionID: b.IDs.Rex("session", res.SessionID), BlockID: b.IDs.Rex("block", res.PaneID)}
	_, before := windowSize(t, fake, res.WindowID)

	changed, err := b.ApplyBlockSize(t.Context(), target, backend.Size{Cols: 160, Rows: 45, CellWidthPx: 8, CellHeightPx: 16})
	if err != nil {
		t.Fatal(err)
	}
	if _, size := windowSize(t, fake, res.WindowID); changed || size != before {
		t.Fatalf("ApplyBlockSize = %v, size %v; want no change from %v while the native client holds the window", changed, size, before)
	}

	b.natives[res.WindowID] = time.Now().Add(-time.Minute)
	changed, err = b.ApplyBlockSize(t.Context(), target, backend.Size{Cols: 150, Rows: 40, CellWidthPx: 8, CellHeightPx: 16})
	if err != nil {
		t.Fatal(err)
	}
	if _, size := windowSize(t, fake, res.WindowID); !changed || size != [2]int{150, 40} {
		t.Fatalf("ApplyBlockSize = %v, size %v; want 150x40 once Rex was used last", changed, size)
	}
}
