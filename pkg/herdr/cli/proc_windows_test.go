//go:build windows

package cli

import (
	"fmt"

	"golang.org/x/sys/windows"
)

const stillActive = 259

func processGone(pid int) bool {
	return checkProcessAlive(pid) != nil
}

func checkProcessAlive(pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return err
	}
	if code != stillActive {
		return fmt.Errorf("process %d exited with code %d", pid, code)
	}
	return nil
}
