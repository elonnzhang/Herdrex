package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// readyEnv names, in the environment of a --daemon child, the channel
// (file descriptor on Unix, loopback addr/token on Windows) on which it says
// that it serves. It closes it either way: a child that fails closes it by
// exiting.
const readyEnv = "HERDREX_READY_FD"

const daemonLANSelectionEnv = "HERDREX_DAEMON_LAN_SELECTION"

// daemonLogEnv names, for a --daemon child, the log file its parent chose,
// for the child's registry record.
const daemonLogEnv = "HERDREX_DAEMON_LOG"

// readyMsg is what a --daemon child writes once it serves.
const readyMsg = "ready\n"

type readyHandle interface {
	io.WriteCloser
	io.StringWriter
}

// readFrom returns what file holds from offset on.
func readFrom(file string, offset int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// daemonLog is the default log file of --daemon for a bridge named name:
// its port, or unix- and a hash of its socket path.
func daemonLog(name string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", errors.New("--daemon: no cache directory for its log; give one with --log")
	}
	return filepath.Join(dir, "herdrex", "herdrex-"+name+".log"), nil
}
