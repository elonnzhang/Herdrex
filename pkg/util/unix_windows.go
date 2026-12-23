//go:build windows

package util

import (
	"fmt"
	"net"
)

func listenUnixPrivate(path string) (net.Listener, error) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("unix socket %s: %w", path, err)
	}
	return ln, nil
}
