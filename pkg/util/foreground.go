package util

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strconv"
)

// ErrNoForeground is the error of ForegroundGroup and GroupLeader when there
// is no such process, or its terminal has no foreground process group.
var ErrNoForeground = errors.New("no foreground process")

// Process is a process on this machine as ps names it: Name is its process
// name (ps's ucomm), Argv0 its argv[0].
type Process struct {
	PID   int
	Name  string
	Argv0 string
}

// ProcessInfo is what native Rex says of a process besides its name:
// its parent, its user, the absolute path of its executable with symlinks
// resolved, and the path it was started through when that leads to the same
// file. A field that cannot be read is empty.
type ProcessInfo struct {
	PPID, UID         int
	Name              string
	Path, InvokedPath string
}

// parseProcArgs is argv[0] from a kern.procargs2 buffer: argc as an int32,
// the exec path, NUL padding, then argv and the environment.
func parseProcArgs(b []byte) (string, error) {
	_, argv0, err := parseProcArgsPath(b)
	return argv0, err
}

// parseProcArgsPath is the exec path and argv[0] from a kern.procargs2
// buffer.
func parseProcArgsPath(b []byte) (string, string, error) {
	if len(b) < 4 {
		return "", "", errors.New("procargs2: short buffer")
	}
	if binary.NativeEndian.Uint32(b) == 0 {
		return "", "", errors.New("procargs2: no arguments")
	}
	b = b[4:]
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return "", "", errors.New("procargs2: no exec path")
	}
	exe := string(b[:i])
	b = bytes.TrimLeft(b[i:], "\x00")
	argv0, _, ok := bytes.Cut(b, []byte{0})
	if !ok || len(argv0) == 0 {
		return "", "", errors.New("procargs2: no argv[0]")
	}
	return exe, string(argv0), nil
}

// parseStat is the comm and the tpgid in a /proc/<pid>/stat line. The comm
// may hold ')' and spaces, so the fields after it start at the last ')'.
func parseStat(b []byte) (comm string, tpgid int, err error) {
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return "", 0, errors.New("stat: no comm")
	}
	// state ppid pgrp session tty_nr tpgid
	f := bytes.Fields(b[end+1:])
	if len(f) < 6 {
		return "", 0, errors.New("stat: no tpgid")
	}
	tpgid, err = strconv.Atoi(string(f[5]))
	if err != nil {
		return "", 0, err
	}
	return string(b[open+1 : end]), tpgid, nil
}

// parseStatPPID is the comm and the ppid in a /proc/<pid>/stat line.
func parseStatPPID(b []byte) (comm string, ppid int, err error) {
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return "", 0, errors.New("stat: no comm")
	}
	// state ppid
	f := bytes.Fields(b[end+1:])
	if len(f) < 2 {
		return "", 0, errors.New("stat: no ppid")
	}
	ppid, err = strconv.Atoi(string(f[1]))
	if err != nil {
		return "", 0, err
	}
	return string(b[open+1 : end]), ppid, nil
}
