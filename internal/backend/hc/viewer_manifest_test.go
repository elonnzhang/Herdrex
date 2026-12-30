package hc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// A rollback that kills a viewer before it read its items manifest removes
// the manifest beside the viewer's control socket.
func TestRollbackRemovesViewerItemsFile(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, r.dir+"/a.txt")
	term := r.terminalOf(t, v)
	sock := term.Labels[labelControl]
	if sock == "" {
		t.Fatal("viewer has no control socket label")
	}
	manifest := backend.OpenItemsFile(sock)
	if err := os.WriteFile(manifest, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	addr, ok := r.b.IDs.Native(v)
	if !ok {
		t.Fatal("viewer block has no hc address")
	}
	w := r.b.snapshot()
	wk := w.WinOf[addr]
	if wk == "" {
		t.Fatalf("viewer terminal %s has no window", addr)
	}
	r.b.rollbackSpawns(t.Context(), spawnRollback{addrs: []spawnedAddr{{wk, addr}}})
	if _, err := os.Stat(manifest); !os.IsNotExist(err) {
		t.Errorf("items manifest remains after rollback: %v", err)
	}
}

// When spawning a viewer fails after ViewerArgv wrote its items manifest,
// the manifest is removed.
func TestFailedViewerSpawnRemovesItemsFile(t *testing.T) {
	r := newViewerRig(t)
	layout := backend.P{"block": map[string]any{"flavor": rex.ViewerFlavor}}
	spec := r.b.leafSpawnSpec(t.Context(), layout, "/tmp", "")
	sock := spec.labels[labelControl]
	if sock == "" {
		t.Fatal("viewer spawn spec has no control socket label")
	}
	if err := os.MkdirAll(r.b.ViewerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := backend.OpenItemsFile(sock)
	if err := os.WriteFile(manifest, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldHC := r.b.HC
	bad := hcctl.NewSocketClient(filepath.Join(filepath.Dir(r.b.ViewerDir), "missing.sock"))
	defer func() { _ = bad.Close() }()
	r.b.HC = bad
	_, _, err := r.b.spawnTerminalFull(t.Context(), "", "", spec, nil)
	r.b.HC = oldHC
	if err == nil {
		t.Fatal("spawning a viewer with unreachable hc succeeded")
	}
	if _, err := os.Stat(manifest); !os.IsNotExist(err) {
		t.Errorf("items manifest remains after the failed spawn: %v", err)
	}
}
