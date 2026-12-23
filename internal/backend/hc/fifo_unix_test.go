//go:build unix

package hc

import (
	"syscall"
	"testing"
)

func makeTestFIFO(t *testing.T, path string) bool {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return true
}
