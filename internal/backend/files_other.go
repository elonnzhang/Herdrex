//go:build freebsd || openbsd || netbsd || dragonfly

package backend

import "os"

func fileStatMeta(os.FileInfo) (uint64, int64) { return 0, 0 }
