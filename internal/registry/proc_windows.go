//go:build windows

package registry

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const stillActive = 259

func defaultAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil || code != stillActive {
		return false
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return false
	}
	base := filepath.Base(windows.UTF16ToString(buf[:n]))
	return strings.EqualFold(base, "herdrex.exe") || strings.EqualFold(base, "herdrex")
}

func stopProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
