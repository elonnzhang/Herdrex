//go:build windows

package hc

import "testing"

func makeTestFIFO(t *testing.T, _ string) bool {
	t.Helper()
	return false
}
