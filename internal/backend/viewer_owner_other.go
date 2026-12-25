//go:build !unix

package backend

import "io/fs"

// ownedByMe is false where Herdrex makes no viewers.
func ownedByMe(fs.FileInfo) bool { return false }
