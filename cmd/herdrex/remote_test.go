package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/util"

	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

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

// herdrex tmux --remote drives the destination's tmux over ssh: here an isolated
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
	cmd.SetArgs(normalizeLANArgs([]string{"tmux", "--remote", "ssh://box", "--new", "--notify=false", "--port", strconv.Itoa(port)}))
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
			t.Fatalf("herdrex tmux --remote exited: %v", err)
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
			t.Fatalf("herdrex tmux --remote: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("herdrex tmux --remote did not stop")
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
	if w := shellWord("=work"); w != `'=work'` {
		t.Errorf("shellWord(=work) = %s, want '=work'", w)
	}
	line := util.RemoteCommand(`printf '%s|%s' "$1" "$2"`, "a\nb", "it's")
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("RemoteCommand with multiline arg contains raw newline: %q", line)
	}
}

// TestRemoteDest: two ports of one address are two destinations, so their
// lock directories and server IDs differ; without a port dest is host, as
// before, so existing lock paths and host IDs stay.
func TestRemoteDest(t *testing.T) {
	for _, c := range []struct{ url, host, dest string }{
		{"ssh://hx@127.0.0.1:2222", "hx@127.0.0.1", "hx@127.0.0.1:2222"},
		{"ssh://hx@127.0.0.1:2223", "hx@127.0.0.1", "hx@127.0.0.1:2223"},
		{"ssh://hx@box", "hx@box", "hx@box"},
		{"ssh://box/tmp/h.sock", "box", "box"},
		{"ssh://[2001:db8::1]:2222", "2001:db8::1", "[2001:db8::1]:2222"},
		{"ssh://hx@[2001:db8::1]", "hx@2001:db8::1", "hx@2001:db8::1"},
	} {
		st, _, err := parseRemote(c.url, nil)
		if err != nil {
			t.Fatalf("parseRemote(%s): %v", c.url, err)
		}
		if st.host != c.host || st.dest != c.dest {
			t.Errorf("parseRemote(%s): host %q dest %q, want %q %q", c.url, st.host, st.dest, c.host, c.dest)
		}
		r := &remote{host: st.host, dest: st.dest}
		if r.id() != c.dest {
			t.Errorf("%s: id %q, want %q", c.url, r.id(), c.dest)
		}
	}
	if r := (&remote{host: "hx@box"}); r.id() != "hx@box" {
		t.Errorf("id without dest = %q, want host", r.id())
	}
}

// TestMarkedLineSkipsBanner: a login banner or MOTD printed before the probe
// does not become the host name or PATH.
func TestMarkedLineSkipsBanner(t *testing.T) {
	out := "Welcome to box!\r\nLast login: Mon\n  * Docs: https://x\nherdrex-path is not here\n\nherdrex-uname:box.lan\n"
	if got := markedLine(out, "herdrex-uname:"); got != "box.lan" {
		t.Errorf("hostname = %q, want box.lan", got)
	}
	out = "motd line\n\nherdrex-path:/usr/bin:/bin:$HOME/bin\r\n"
	if got := markedLine(out, "herdrex-path:"); got != "/usr/bin:/bin:$HOME/bin" {
		t.Errorf("PATH = %q", got)
	}
	if got := markedLine("only a banner\n", "herdrex-path:"); got != "" {
		t.Errorf("no marker: got %q, want empty", got)
	}
}
