//go:build unix

package cli

import "syscall"

func processGone(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH
}

func checkProcessAlive(pid int) error {
	return syscall.Kill(pid, 0)
}
