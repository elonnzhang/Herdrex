//go:build windows

package common

import "os"

func openReadOnlyNonBlock(path string) (*os.File, error) {
	return os.Open(path)
}
