//go:build darwin || linux

package viewer

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO is not a regular file: Check and Detect refuse it, and opening it
// in the viewer does not block.
func TestFifoIsRejected(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "pipe")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip("cannot make a fifo:", err)
	}

	declined, err := Check([]Item{{Kind: "file", Path: p}}, 0)
	if declined || err == nil || err.Error() != "cannot open "+p+": it is not a regular file" {
		t.Errorf("Check(fifo) = %v, %v; want not a regular file", declined, err)
	}
	if _, err := Detect(p); err == nil {
		t.Error("Detect(fifo) did not fail")
	}

	done := make(chan []string, 1)
	go func() {
		v := New([]Item{{Kind: "file", Path: p}}, 0)
		done <- screen(v, 90, 14)
	}()
	select {
	case got := <-done:
		if joined := strings.Join(got, "\n"); !strings.Contains(joined, "cannot open pipe: it is not a regular file") {
			t.Fatalf("fifo screen:\n%s", joined)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("opening a FIFO blocked the viewer")
	}
}

// Stepping into a FIFO from a folder does not block either.
func TestFolderSpecialEntryDoesNotBlock(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(d, "b.fifo"), 0o600); err != nil {
		t.Skip("cannot make a fifo:", err)
	}
	done := make(chan []string, 1)
	go func() {
		v := New([]Item{{Kind: "directory", Path: d}}, 0)
		v.Key("]")
		v.Key("]")
		done <- screen(v, 90, 14)
	}()
	select {
	case got := <-done:
		if joined := strings.Join(got, "\n"); !strings.Contains(joined, "cannot open b.fifo: it is not a regular file") {
			t.Fatalf("fifo entry screen:\n%s", joined)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stepping into a FIFO blocked the viewer")
	}
}
