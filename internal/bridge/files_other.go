//go:build !darwin && !linux

package bridge

import "os"

func fileStatMeta(os.FileInfo) (uint64, int64) { return 0, 0 }
