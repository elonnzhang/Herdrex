//go:build darwin || linux

package util

import (
	"os"
	"syscall"
	"unsafe"
)

// stderrWidth is how many columns the terminal on stderr has, or 0 when
// stderr is not a terminal.
func stderrWidth() int {
	var ws struct{ rows, cols, x, y uint16 }
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stderr.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if errno != 0 {
		return 0
	}
	return int(ws.cols)
}
