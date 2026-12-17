//go:build darwin

package hcbridge

import (
	"os"
	"syscall"
)

func fileStatMeta(info os.FileInfo) (ino uint64, ctime int64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino, st.Ctimespec.Nano()
	}
	return 0, 0
}
