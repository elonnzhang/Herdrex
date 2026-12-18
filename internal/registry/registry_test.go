package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestRecordDaemonJSONAndLegacyNormalization(t *testing.T) {
	// Foreground record must always serialize "daemon": false (no omitempty).
	fgBytes, err := json.Marshal(Record{PID: 1, URLs: []string{"http://127.0.0.1:7388"}, Daemon: false})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fgBytes), `"daemon":false`) {
		t.Fatalf("foreground JSON missing explicit daemon=false: %s", fgBytes)
	}

	// Daemon record serializes "daemon": true.
	bgBytes, err := json.Marshal(Record{PID: 2, URLs: []string{"http://127.0.0.1:7389"}, Daemon: true, Log: "/tmp/a.log"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bgBytes), `"daemon":true`) {
		t.Fatalf("daemon JSON missing daemon=true: %s", bgBytes)
	}

	// Legacy record written by older herdrex (has "log", no "daemon" key) normalizes to Daemon=true.
	dir := t.TempDir()
	alive = func(int) bool { return true }
	t.Cleanup(func() { alive = defaultAlive })
	legacy := `{"pid":42,"version":"0.2.1","started_at":"2026-01-01T00:00:00Z","urls":["http://127.0.0.1:7388"],"herdr_socket":"/tmp/h.sock","temporary":true,"log":"/tmp/h.log"}`
	if err := os.WriteFile(filepath.Join(dir, "42.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, ok := Find(dir, 42)
	if !ok {
		t.Fatal("legacy record not found")
	}
	if !rec.Daemon {
		t.Errorf("legacy record with log should normalize Daemon=true, got false")
	}
	if !rec.OwnsServer {
		t.Errorf("legacy temporary record should normalize OwnsServer=true, got false")
	}
}
