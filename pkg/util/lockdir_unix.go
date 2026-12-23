//go:build unix

package util

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockDir returns a private directory under /tmp for the one process that
// holds it, named prefix and a digest of seed and the user, and a function
// that releases it. The directory is made with mode 0700 and must be owned by
// this user. LockDir takes an exclusive lock on its "lock" file, or returns
// ErrLocked, and removes a stale socket left at each of sockets (names in the
// directory), refusing to replace anything that is not a socket.
func LockDir(prefix, seed string, sockets ...string) (string, func(), error) {
	digest := sha256.Sum256(fmt.Appendf(nil, "%d\x00%s", os.Getuid(), seed))
	dir := filepath.Join("/tmp", prefix+hex.EncodeToString(digest[:8]))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, fmt.Errorf("create %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", nil, fmt.Errorf("inspect %s: %w", dir, err)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !ok || owner.Uid != uint32(os.Getuid()) || info.Mode().Perm()&0o077 != 0 {
		return "", nil, fmt.Errorf("%s is not a private directory owned by this user", dir)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("open lock in %s: %w", dir, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", nil, ErrLocked
	}
	unlock := func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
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
