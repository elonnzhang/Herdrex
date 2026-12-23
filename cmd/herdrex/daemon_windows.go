//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

type tcpReadyHandle struct {
	conn  net.Conn
	token string
}

func (h *tcpReadyHandle) Write(p []byte) (int, error) {
	if _, err := io.WriteString(h.conn, h.token+" "); err != nil {
		return 0, err
	}
	return h.conn.Write(p)
}

func (h *tcpReadyHandle) WriteString(s string) (int, error) {
	return io.WriteString(h.conn, h.token+" "+s)
}

func (h *tcpReadyHandle) Close() error {
	return h.conn.Close()
}

// daemonize runs this command again detached in the background on Windows,
// waiting for it to signal readiness over a one-shot loopback socket or exit.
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	tokBytes := make([]byte, 16)
	if _, err := rand.Read(tokBytes); err != nil {
		return err
	}
	token := hex.EncodeToString(tokBytes)

	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Env = append(os.Environ(), readyEnv+"="+ln.Addr().String()+"/"+token, daemonLogEnv+"="+logFile)
	if len(lanIPs) > 0 {
		ips := make([]string, len(lanIPs))
		for i, ip := range lanIPs {
			ips[i] = ip.String()
		}
		cmd.Env = append(cmd.Env, daemonLANSelectionEnv+"="+strings.Join(ips, ","))
	}
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	readyCh := make(chan bool, 1)
	go func() {
		want := token + " " + readyMsg
		for {
			c, err := ln.Accept()
			if err != nil {
				readyCh <- false
				return
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			msg, _ := io.ReadAll(io.LimitReader(c, 256))
			_ = c.Close()
			if string(msg) == want {
				readyCh <- true
				return
			}
		}
	}()

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	var ok bool
	select {
	case ok = <-readyCh:
	case <-exited:
		_ = ln.Close()
		ok = <-readyCh
	}
	if !ok {
		<-exited
		if out, err := readFrom(logFile, start); err == nil {
			os.Stderr.Write(out)
		}
		return fmt.Errorf("herdrex did not start in the background; its log is %s", logFile)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	log.Printf("herdrex runs in the background as pid %d, logging to %s", pid, logFile)
	log.Printf("stop it with: herdrex stop %d", pid)
	return nil
}

func daemonReady() readyHandle {
	v, ok := os.LookupEnv(readyEnv)
	if !ok {
		return nil
	}
	os.Unsetenv(readyEnv)
	addr, token, ok := strings.Cut(v, "/")
	if !ok || addr == "" || token == "" {
		return nil
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil
	}
	return &tcpReadyHandle{conn: conn, token: token}
}
