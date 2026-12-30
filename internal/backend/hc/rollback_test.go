package hc

import (
	"context"
	"testing"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

// Rollback kills the terminals it spawned and refreshes the world even when
// the request that spawned them has already been cancelled or expired.
func TestRollbackSpawnsCleansUpAfterCancelledContext(t *testing.T) {
	fs, b, _ := startTestBackend(t, "")
	b.PersistDoc = false
	fs.AddTerminal(hcctl.Terminal{Name: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	addr, err := b.spawnTerminal(t.Context(), "", "", spawnSpec{cwd: "/tmp", argv: []string{"sh"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := b.snapshot()
	wk := w.WinOf[addr]
	if w.ByAddr[addr] == nil || wk == "" {
		t.Fatalf("spawned terminal %s is not in the world (window %q)", addr, wk)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b.rollbackSpawns(ctx, spawnRollback{addrs: []spawnedAddr{{wk, addr}}})

	if term, ok := fs.TerminalSnapshot(addr); ok && term.State != "finished" {
		t.Errorf("terminal %s after rollback has state %q, want finished", addr, term.State)
	}
	if blk := b.snapshot().ByAddr[addr]; blk != nil {
		t.Errorf("world still has block %s after rollback with a cancelled context", addr)
	}
}
