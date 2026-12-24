//go:build !unix

package hc

import "io/fs"

// ownedByMe is false where Herdrex makes no viewers.
func ownedByMe(fs.FileInfo) bool { return false }
