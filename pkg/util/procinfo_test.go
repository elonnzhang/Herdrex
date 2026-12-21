package util

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// Describe names a process's executable as native Rex does, by the path it
// was started through and the file that path leads to, and its parent:
// native Rex reported pi's node as invoked_path
// …/pi-node/current/bin/node and path …/node-v22…/bin/node.
func TestDescribeChild(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no in-process reads here")
	}
	dir := t.TempDir()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}
	real, err := filepath.EvalSymlinks(sleep)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "nap")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	d, err := Describe(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if d.PPID != os.Getpid() {
		t.Errorf("ppid = %d; want %d", d.PPID, os.Getpid())
	}
	if d.Path != real {
		t.Errorf("path = %q; want %q", d.Path, real)
	}
	if runtime.GOOS == "darwin" && d.InvokedPath != link {
		t.Errorf("invoked_path = %q; want %q", d.InvokedPath, link)
	}
	if d.UID != os.Getuid() {
		t.Errorf("uid = %d; want %d", d.UID, os.Getuid())
	}
	if d.Start == 0 {
		t.Error("start = 0; want non-zero start time")
	}
	id, err := Identify(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if id != d.ID() {
		t.Errorf("Identify = %+v; want %+v", id, d.ID())
	}
	if _, err := Describe(1 << 30); err == nil {
		t.Error("Describe of no process: no error")
	}
	if _, err := Identify(1 << 30); err == nil {
		t.Error("Identify of no process: no error")
	}
}
