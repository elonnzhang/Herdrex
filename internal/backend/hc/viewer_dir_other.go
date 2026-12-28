//go:build !unix

package hc

import "io/fs"

// ownedViewerDir is false where Herdrex makes no viewers.
func ownedViewerDir(fs.FileInfo) bool { return false }
