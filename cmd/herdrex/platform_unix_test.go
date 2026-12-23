//go:build unix

package main

import (
	"io"
	"os"
	"strconv"
	"syscall"
	"testing"
)

// setupDaemonReadyEnv configures readyEnv for a --daemon child test and returns
// a function that reads whatever the child wrote once its ready handle closes.
func setupDaemonReadyEnv(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	fd, err := syscall.Dup(int(w.Fd()))
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(readyEnv, strconv.Itoa(fd))
	return func() string {
		msg, _ := io.ReadAll(r)
		return string(msg)
	}
}

func makeTestFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}
