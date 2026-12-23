//go:build unix

package registry

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func defaultAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && filepath.Base(strings.TrimSpace(string(out))) == "herdrex"
}

func stopProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}
