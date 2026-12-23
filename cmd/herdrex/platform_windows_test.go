//go:build windows

package main

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// setupDaemonReadyEnv configures readyEnv for a --daemon child test on Windows
// and returns a function that reads the readiness message sent by the child.
func setupDaemonReadyEnv(t *testing.T) func() string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const token = "test-ready-token"
	msgCh := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			msgCh <- ""
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		raw, _ := io.ReadAll(io.LimitReader(c, 256))
		msgCh <- strings.TrimPrefix(string(raw), token+" ")
	}()
	t.Cleanup(func() { _ = ln.Close() })
	t.Setenv(readyEnv, ln.Addr().String()+"/"+token)
	return func() string {
		return <-msgCh
	}
}

func makeTestFIFO(t *testing.T, _ string) {
	t.Helper()
	t.Skip("FIFOs are not supported on Windows")
}
