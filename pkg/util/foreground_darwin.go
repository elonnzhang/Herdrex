package util

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// kinfo is the kinfo_proc of pid. A pid with no process gives an empty
// answer, which x/sys reports as EIO.
func kinfo(pid int) (*unix.KinfoProc, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.EIO) || err == nil && k.Proc.P_pid != int32(pid) {
		return nil, ErrNoForeground
	}
	return k, err
}

// ForegroundGroup is the foreground process group of the controlling
// terminal of pid, such as a tmux pane's pane_pid.
func ForegroundGroup(pid int) (int, error) {
	k, err := kinfo(pid)
	if err != nil {
		return 0, err
	}
	if k.Eproc.Tpgid <= 0 {
		return 0, ErrNoForeground
	}
	return int(k.Eproc.Tpgid), nil
}

// GroupLeader is the process that leads process group pgid, the one whose
// pid is pgid.
func GroupLeader(pgid int) (Process, error) {
	k, err := kinfo(pgid)
	if err != nil {
		return Process{}, err
	}
	args, err := unix.SysctlRaw("kern.procargs2", pgid)
	if err != nil {
		return Process{}, err
	}
	argv0, err := parseProcArgs(args)
	if err != nil {
		return Process{}, err
	}
	name, _, _ := bytes.Cut(k.Proc.P_comm[:], []byte{0})
	return Process{PID: pgid, Name: string(name), Argv0: argv0}, nil
}

func procID(k *unix.KinfoProc) ProcessID {
	name, _, _ := bytes.Cut(k.Proc.P_comm[:], []byte{0})
	start := int64(k.Proc.P_starttime.Sec)*1_000_000 + int64(k.Proc.P_starttime.Usec)
	return ProcessID{Start: start, PPID: int(k.Eproc.Ppid), Name: string(name)}
}

// Identify reads the ProcessID of pid in-process.
func Identify(pid int) (ProcessID, error) {
	k, err := kinfo(pid)
	if err != nil {
		return ProcessID{}, err
	}
	return procID(k), nil
}

// Describe is what native Rex says of process pid besides its name, read
// in-process. The exec path that kern.procargs2 gives is the path the
// process was started through, and Path is the file it leads to.
func Describe(pid int) (ProcessInfo, error) {
	k, err := kinfo(pid)
	if err != nil {
		return ProcessInfo{}, err
	}
	id := procID(k)
	d := ProcessInfo{PPID: id.PPID, UID: int(k.Eproc.Ucred.Uid), Start: id.Start, Name: id.Name}
	args, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		// Another user's process: Rex leaves the path out too.
		return d, nil
	}
	exe, _, err := parseProcArgsPath(args)
	if err != nil || !filepath.IsAbs(exe) {
		return d, nil
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return d, nil
	}
	d.Path = real
	if a, err := os.Stat(exe); err == nil {
		if b, err := os.Stat(real); err == nil && os.SameFile(a, b) {
			d.InvokedPath = exe
		}
	}
	return d, nil
}
