package util

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// stat is the comm and tpgid of pid, from /proc/<pid>/stat.
func stat(pid int) (string, int, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, ErrNoForeground
	}
	if err != nil {
		return "", 0, err
	}
	return parseStat(b)
}

// ForegroundGroup is the foreground process group of the controlling
// terminal of pid, such as a tmux pane's pane_pid.
func ForegroundGroup(pid int) (int, error) {
	_, tpgid, err := stat(pid)
	if err != nil {
		return 0, err
	}
	if tpgid <= 0 {
		return 0, ErrNoForeground
	}
	return tpgid, nil
}

// GroupLeader is the process that leads process group pgid, the one whose
// pid is pgid.
func GroupLeader(pgid int) (Process, error) {
	comm, _, err := stat(pgid)
	if err != nil {
		return Process{}, err
	}
	cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pgid) + "/cmdline")
	if errors.Is(err, fs.ErrNotExist) {
		return Process{}, ErrNoForeground
	}
	if err != nil {
		return Process{}, err
	}
	argv0, _, _ := bytes.Cut(cmdline, []byte{0})
	if len(argv0) == 0 {
		return Process{}, errors.New("cmdline: no argv[0]")
	}
	return Process{PID: pgid, Name: comm, Argv0: string(argv0)}, nil
}

// Identify reads the ProcessID of pid from /proc/<pid>/stat.
func Identify(pid int) (ProcessID, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, fs.ErrNotExist) {
		return ProcessID{}, ErrNoForeground
	}
	if err != nil {
		return ProcessID{}, err
	}
	return parseStatID(b)
}

// Describe is what native Rex says of process pid besides its name, read
// from /proc. Linux keeps only the resolved executable, so InvokedPath is
// left empty.
func Describe(pid int) (ProcessInfo, error) {
	id, err := Identify(pid)
	if err != nil {
		return ProcessInfo{}, err
	}
	dir := "/proc/" + strconv.Itoa(pid)
	d := ProcessInfo{PPID: id.PPID, Start: id.Start, Name: id.Name}
	if st, err := os.Stat(dir); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			d.UID = int(sys.Uid)
		}
	}
	if exe, err := os.Readlink(dir + "/exe"); err == nil {
		d.Path = exe
	}
	return d, nil
}
