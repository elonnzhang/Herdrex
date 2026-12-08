package registry

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Records come back oldest first; the record of a process that is gone is
// skipped and removed, and so are files that are not records.
func TestAll(t *testing.T) {
	dir := t.TempDir()
	running := map[int]bool{10: true, 20: true}
	alive = func(pid int) bool { return running[pid] }
	t.Cleanup(func() { alive = defaultAlive })
	now := time.Now()
	for _, r := range []Record{
		{PID: 20, StartedAt: now, URLs: []string{"http://127.0.0.1:7389"}},
		{PID: 10, StartedAt: now.Add(-time.Minute), URLs: []string{"http://127.0.0.1:7388"}},
		{PID: 30, StartedAt: now.Add(-time.Hour)},
	} {
		if _, err := Write(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "7.json"), []byte(`{"pid":8}`), 0o600) // name and pid disagree
	var pids []int
	for r := range All(dir) {
		pids = append(pids, r.PID)
	}
	if !slices.Equal(pids, []int{10, 20}) {
		t.Fatalf("pids %v, want [10 20]", pids)
	}
	if _, err := os.Stat(filepath.Join(dir, "30.json")); !os.IsNotExist(err) {
		t.Errorf("the record of a gone process stays: %v", err)
	}
	if r, ok := Find(dir, 20); !ok || r.URLs[0] != "http://127.0.0.1:7389" {
		t.Errorf("Find(20) = %+v %v", r, ok)
	}
	if _, ok := Find(dir, 30); ok {
		t.Error("Find found a gone process")
	}
}

// The remove function Write returns deletes the record; a missing directory
// lists nothing.
func TestWriteRemove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bridges")
	alive = func(int) bool { return true }
	t.Cleanup(func() { alive = defaultAlive })
	remove, err := Write(dir, Record{PID: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Find(dir, 5); !ok {
		t.Fatal("no record after Write")
	}
	remove()
	if _, ok := Find(dir, 5); ok {
		t.Fatal("record after remove")
	}
	for range All(filepath.Join(dir, "missing")) {
		t.Fatal("a missing directory yields records")
	}
}

// Stop refuses a pid without a record, so it never signals another program.
func TestStopNeedsRecord(t *testing.T) {
	if err := Stop(t.TempDir(), os.Getpid(), time.Second); err == nil {
		t.Fatal("Stop signalled a pid without a record")
	}
}

// A live process that is not herdrex does not count, so a reused pid is not
// taken for a bridge.
func TestAliveNeedsHerdrex(t *testing.T) {
	if defaultAlive(os.Getpid()) {
		t.Fatal("the test binary counts as herdrex")
	}
	if defaultAlive(1 << 30) {
		t.Fatal("a pid that does not exist counts")
	}
}
