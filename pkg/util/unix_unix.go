//go:build unix

package util

import (
	"fmt"
	"net"
	"os"
	"syscall"
)

func listenUnixPrivate(path string) (net.Listener, error) {
	old := syscall.Umask(0o177) // no window in which others may connect
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("unix socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("unix socket %s: %w", path, err)
	}
	return ln, nil
}
