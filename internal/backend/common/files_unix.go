//go:build unix

package common

import (
	"os"
	"syscall"
)

func openReadOnlyNonBlock(path string) (*os.File, error) {
	return os.OpenFile(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
}
