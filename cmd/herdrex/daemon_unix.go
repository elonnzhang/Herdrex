//go:build unix

package main

import (
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// daemonize runs this command again in the background, in a session of its
// own so that closing the terminal does not end it, with its output
// appended to logFile. It returns once the child serves, or when it has
// failed, with what the child logged.
func daemonize(logFile string, lanIPs []netip.Addr) error {
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	start, err := lf.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Env = append(os.Environ(), readyEnv+"=3", daemonLogEnv+"="+logFile)
	if len(lanIPs) > 0 {
		ips := make([]string, len(lanIPs))
		for i, ip := range lanIPs {
			ips[i] = ip.String()
		}
		cmd.Env = append(cmd.Env, daemonLANSelectionEnv+"="+strings.Join(ips, ","))
	}
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return err
	}
	msg, _ := io.ReadAll(r)
	if string(msg) != readyMsg {
		cmd.Wait()
		if out, err := readFrom(logFile, start); err == nil {
			os.Stderr.Write(out)
		}
		return fmt.Errorf("herdrex did not start in the background; its log is %s", logFile)
	}
	pid := cmd.Process.Pid
	cmd.Process.Release()
	log.Printf("herdrex runs in the background as pid %d, logging to %s", pid, logFile)
	log.Printf("stop it with: kill %d", pid)
	return nil
}

// daemonReady is the descriptor a --daemon child reports on, or nil when
// this process is not one. It keeps the descriptor from the processes this
// one starts, such as a Herdr server, which would otherwise hold it open
// after this one has closed it.
func daemonReady() readyHandle {
	v, ok := os.LookupEnv(readyEnv)
	if !ok {
		return nil
	}
	os.Unsetenv(readyEnv)
	fd, err := strconv.Atoi(v)
	if err != nil {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "ready")
}
