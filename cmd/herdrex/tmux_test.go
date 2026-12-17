package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/registry"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/tmux"
)

func TestPrintBridgesTmux(t *testing.T) {
	for _, tc := range []struct {
		temp bool
		want string
	}{
		{false, "tmux:/tmp/tmux-501/default"},
		{true, "tmux:/tmp/herdrex-tmux-abc/tmux.sock (new)"},
	} {
		sock := "/tmp/tmux-501/default"
		if tc.temp {
			sock = "/tmp/herdrex-tmux-abc/tmux.sock"
		}
		var buf bytes.Buffer
		err := printBridges(&buf, []registry.Record{{
			PID: 1, StartedAt: time.Now(), URLs: []string{"http://127.0.0.1:7390"},
			Backend: registry.BackendTmux, HerdrSocket: sock, Temporary: tc.temp,
		}}, false)
		if err != nil || !strings.Contains(buf.String(), tc.want) {
			t.Fatalf("temp=%v: %q (%v), want %q", tc.temp, buf.String(), err, tc.want)
		}
	}
}

func TestTmuxCommandValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tmux", "--tmux-socket", "/tmp/a.sock", "--tmux-name", "x"}, "give one"},
		{[]string{"tmux", "--new", "--start"}, "--new picks the socket itself"},
		{[]string{"tmux", "--new", "--tmux-name", "x"}, "--new picks the socket itself"},
		{[]string{"tmux", "--start"}, "--start needs"},
		{[]string{"tmux", "--log", "/tmp/a.log"}, "--log needs --daemon"},
		{[]string{"tmux", "--listen", "unix:///tmp/t.sock", "--port", "7399"}, "needs a TCP address"},
		{[]string{"tmux", "test", "--add-host="}, "--add-host must name a host"},
		{[]string{"tmux", "stray"}, "unexpected argument"},
	} {
		cmd := command()
		cmd.SetArgs(normalizeLANArgs(tc.args))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("args %v: err = %v, want %q", tc.args, err, tc.want)
		}
	}
	for _, args := range [][]string{{"tmux", "--help"}, {"tmux", "test", "--help"}} {
		cmd := command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), "--tmux-socket") && args[1] == "--help" {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
	}
}

func TestRunTmuxOffline(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	sockDir, err := os.MkdirTemp("/tmp", "hrx-tmuxcmd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "rex.sock")

	fs := tmux.NewFakeServer()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runTmux(ctx, tmuxOptions{options: options{socket: sock, notify: true}, driver: fs})
	}()
	waitUntil := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(waitUntil) {
			t.Fatal("the bridge did not listen")
		}
		time.Sleep(20 * time.Millisecond)
	}
	c, err := rexcli.Dial(ctx, unixURL(sock), &rexcli.Options{Kind: "cli", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var st struct {
		HostID string `json:"host_id"`
	}
	if err := c.Call(ctx, "server.status", nil, &st); err != nil || st.HostID == "" {
		t.Fatalf("server.status = %+v, %v", st, err)
	}
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := c.Call(ctx, "session.create", map[string]any{"label": "offline"}, &created); err != nil || created.SessionID == "" {
		t.Fatalf("session.create = %+v, %v", created, err)
	}
	var list struct {
		Sessions []struct {
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := c.Call(ctx, "session.list", nil, &list); err != nil || len(list.Sessions) != 1 || list.Sessions[0].Label != "offline" {
		t.Fatalf("session.list = %+v, %v", list, err)
	}

	files, _ := filepath.Glob(filepath.Join(state, "herdrex", "bridges", "*.json"))
	if len(files) != 1 {
		t.Fatalf("registry files = %v", files)
	}
	raw, _ := os.ReadFile(files[0])
	var rec registry.Record
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Backend != registry.BackendTmux || rec.HerdrSocket != fs.SocketPath {
		t.Fatalf("registry record = %+v (%v)", rec, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runTmux: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runTmux did not stop")
	}
	if files, _ := filepath.Glob(filepath.Join(state, "herdrex", "bridges", "*.json")); len(files) != 0 {
		t.Fatalf("registry left behind: %v", files)
	}
}
