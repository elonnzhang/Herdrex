package util

import (
	"bytes"
	"errors"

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
