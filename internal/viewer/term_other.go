//go:build !darwin && !linux

package viewer

import (
	"errors"
	"os"
)

// TTY is the process's controlling terminal; this system has none the
// viewer can use.
type TTY struct{}

// OpenTTY fails: the viewer runs on macOS and Linux only.
func OpenTTY() (*TTY, error) { return nil, errors.New("the viewer runs on macOS and Linux only") }

func (*TTY) Read([]byte) (int, error)    { return 0, errors.ErrUnsupported }
func (*TTY) Write(p []byte) (int, error) { return len(p), nil }
func (*TTY) Size() (int, int, error)     { return 0, 0, errors.ErrUnsupported }
func (*TTY) Resized() <-chan os.Signal   { return nil }
func (*TTY) Restore()                    {}
