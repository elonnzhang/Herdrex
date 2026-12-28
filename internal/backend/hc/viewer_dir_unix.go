//go:build unix

package hc

import (
	"io/fs"
	"os"
	"syscall"
)

// ownedViewerDir reports whether this user owns the folder fi describes.
func ownedViewerDir(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
