//go:build windows

package util

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// LockDir returns a per-user directory under os.TempDir() for the one process
// that holds it, takes a non-blocking exclusive Windows file lock on "lock",
// and removes stale sockets named in sockets.
func LockDir(prefix, seed string, sockets ...string) (string, func(), error) {
	user := os.Getenv("USERNAME")
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s", user, seed))
	dir := filepath.Join(os.TempDir(), prefix+hex.EncodeToString(digest[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("create %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", nil, fmt.Errorf("inspect %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, fmt.Errorf("%s is not a private directory", dir)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("open lock in %s: %w", dir, err)
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		lock.Close()
		return "", nil, ErrLocked
	}
	unlock := func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, &uol)
		_ = lock.Close()
	}
	for _, name := range sockets {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			unlock()
			return "", nil, fmt.Errorf("inspect stale socket %s: %w", path, err)
		}
		if info.Mode()&os.ModeSocket == 0 {
			unlock()
			return "", nil, fmt.Errorf("refusing to replace non-socket at %s", path)
		}
		if err := os.Remove(path); err != nil {
			unlock()
			return "", nil, fmt.Errorf("remove stale socket %s: %w", path, err)
		}
	}
	return dir, unlock, nil
}
