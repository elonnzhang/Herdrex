//go:build !darwin && !linux

package util

// stderrWidth is 0, unknown, where herdrex cannot ask the terminal.
func stderrWidth() int { return 0 }
