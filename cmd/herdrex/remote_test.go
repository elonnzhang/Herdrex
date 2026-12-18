package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/util"

	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func TestParseHostSSH(t *testing.T) {
	cases := []struct {
		name string
		args []string
		ok   func(h host, st sshTarget) bool
		err  string
	}{
		{name: "tmux name", args: []string{"tmux", "--tmux-name", "work", "host"},
			ok: func(h host, st sshTarget) bool { return h.(*tmuxOptions).tmuxName == "work" && st.host == "host" }},
		{name: "tmux -L is ssh's", args: []string{"tmux", "-L", "8080:localhost:80", "host"},
			ok: func(h host, st sshTarget) bool {
				return h.(*tmuxOptions).tmuxName == "" && slices.Equal(st.sshArgs, []string{"-L", "8080:localhost:80"})
			}},
		{name: "tmux new with name", args: []string{"tmux", "--new", "--tmux-name", "x", "host"}, err: "--new"},
		{name: "hc session", args: []string{"hc", "host", "--hc-session", "dev"},
			ok: func(h host, st sshTarget) bool { return h.(*hcOptions).hcSession == "dev" }},
		{name: "hc new", args: []string{"hc", "--new", "host"}, err: "unknown flag new"},
		{name: "hc multi-host", args: []string{"hc", "host", "--multi-host"}, err: "unknown flag multi-host"},
		{name: "herdr relative socket", args: []string{"herdr", "--herdr-socket", "x.sock", "host"}, err: "absolute"},
		{name: "destination with dash", args: []string{"tmux", "--", "-host"}, err: "must not start"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(c.args[0])
			st, err := parseHostSSH(h, c.args[1:])
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil || !c.ok(h, st) {
				t.Fatalf("got %+v %+v, %v", h, st, err)
			}
		})
	}
}

// loopbackSSH runs the remote command here with sh, as ssh would run it on
// the destination, and accepts -O exit.
const loopbackSSH = `#!/bin/sh
while [ $# -gt 0 ]; do
  case $1 in
  -O) exit 0 ;;
  -[oplFiJSLRDWEcmbBeQwIk]) shift 2 ;;
  -*) shift ;;
  *) break ;;
  esac
done
shift
exec sh -c "$*"
`

// herdrex tmux ssh drives the destination's tmux over ssh: here an isolated
// tmux server that a loopback ssh reaches.
func TestTmuxOverSSH(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(loopbackSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+filepath.Dir(tmuxPath)+":/usr/bin:/bin")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX", "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command()
	cmd.SetArgs(normalizeLANArgs([]string{"tmux", "ssh", "--new", "--notify=false", "--port", strconv.Itoa(port), "box"}))
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	url := "http://127.0.0.1:" + strconv.Itoa(port)
	var c *rexcli.Conn
	for deadline := time.Now().Add(10 * time.Second); ; {
		if c, err = rexcli.Dial(ctx, url, &rexcli.Options{Kind: "cli", Name: "test"}); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("herdrex tmux ssh exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial %s: %v", url, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer c.Close()
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := c.Call(ctx, "session.create", map[string]any{"label": "remote"}, &created); err != nil || created.SessionID == "" {
		t.Fatalf("session.create = %+v, %v", created, err)
	}
	var list struct {
		Sessions []struct {
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := c.Call(ctx, "session.list", nil, &list); err != nil || len(list.Sessions) != 1 || list.Sessions[0].Label != "remote" {
		t.Fatalf("session.list = %+v, %v", list, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("herdrex tmux ssh: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("herdrex tmux ssh did not stop")
	}
}

func TestAttachCommand(t *testing.T) {
	r := &remote{args: []string{"-p", "2222", "-o", "ProxyJump=a b"}, host: "hx@box"}
	got := r.attachCommand("exec tmux -u -S /tmp/x.sock attach")
	want := "ssh -p 2222 -o 'ProxyJump=a b' -t hx@box " + util.ShellQuote(remotePath()+"exec tmux -u -S /tmp/x.sock attach")
	if got != want {
		t.Errorf("attachCommand =\n%s\nwant\n%s", got, want)
	}
	if w := shellWord("/tmp/it's"); w != `'/tmp/it'\''s'` {
		t.Errorf("shellWord = %s", w)
	}
}
