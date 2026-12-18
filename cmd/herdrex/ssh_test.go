package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// parseHost runs herdrex with args up to the point where it would serve,
// and returns the backend and the --remote destination it would serve.
func parseHost(args ...string) (host, *sshTarget, error) {
	var h host
	var st *sshTarget
	old := runHost
	defer func() { runHost = old }()
	runHost = func(_ context.Context, got host, t *sshTarget) error { h, st = got, t; return nil }
	cmd := command()
	cmd.SetArgs(normalizeLANArgs(args))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	return h, st, err
}

func TestParseRemote(t *testing.T) {
	cases := []struct {
		url, host, name, socket string
		sshArgs                 []string
	}{
		{url: "ssh://box", host: "box", name: "box"},
		{url: "ssh://box/", host: "box", name: "box"},
		{url: "ssh://you@box:2222/tmp/x.sock", host: "you@box", name: "you@box:2222/tmp/x.sock", socket: "/tmp/x.sock", sshArgs: []string{"-p", "2222"}},
		{url: "ssh://[2001:db8::1]:2222", host: "2001:db8::1", name: "[2001:db8::1]:2222", sshArgs: []string{"-p", "2222"}},
		{url: "ssh://box/tmp/a%20b.sock", host: "box", name: "box/tmp/a%20b.sock", socket: "/tmp/a b.sock"},
	}
	for _, c := range cases {
		st, socket, err := parseRemote(c.url, nil)
		if err != nil {
			t.Errorf("%s: %v", c.url, err)
			continue
		}
		if st.host != c.host || st.name != c.name || socket != c.socket || !slices.Equal(st.sshArgs, c.sshArgs) {
			t.Errorf("%s: host %q name %q socket %q ssh %q, want %q %q %q %q", c.url, st.host, st.name, socket, st.sshArgs, c.host, c.name, c.socket, c.sshArgs)
		}
	}
	for _, url := range []string{
		"box", "you@box", "http://box", "ssh:box", "ssh://", "ssh://box?x=1", "ssh://box?", "ssh://box#f",
		"ssh://you:pw@box", "ssh://@box", "ssh://box:0", "ssh://box:", "ssh://box:99999", "ssh://2001:db8::1", "ssh://-oProxyCommand=x",
		"ssh://-oProxyCommand=x@box",
	} {
		if st, _, err := parseRemote(url, nil); err == nil {
			t.Errorf("%s: accepted as %+v", url, st)
		}
	}
	st, _, err := parseRemote("ssh://box:22", []string{"ProxyJump=jump", "IdentityFile ~/.ssh/k", "Compression\tyes"})
	if want := []string{"-p", "22", "-o", "ProxyJump=jump", "-o", "IdentityFile ~/.ssh/k", "-o", "Compression\tyes"}; err != nil || !slices.Equal(st.sshArgs, want) {
		t.Errorf("ssh options: %q, %v; want %q", st.sshArgs, err, want)
	}
	for _, o := range []string{"", " ", "=x", "ProxyJump", "SessionType=none", "RemoteCommand ls", "forkafterauthentication=yes", "RequestTTY=yes", "StdinNull=yes"} {
		if _, _, err := parseRemote("ssh://box", []string{o}); err == nil {
			t.Errorf("--ssh-option %q accepted", o)
		}
	}
}

func TestRemoteFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		ok   func(h host, st *sshTarget) bool
		err  string
	}{
		{name: "herdr", args: []string{"--remote", "ssh://box"}, ok: func(h host, st *sshTarget) bool {
			o := h.opts()
			return st.host == "box" && o.sock == "" && o.port == 17388 && o.autoPort
		}},
		{name: "shared flags", args: []string{"--remote", "ssh://box", "--port", "7400", "--add-host=x", "--notify=false", "--allow", "10.0.0.0/8,192.168.1.9", "--allow-for", "90m"},
			ok: func(h host, st *sshTarget) bool {
				o := h.opts()
				return o.port == 7400 && !o.autoPort && o.addHost == "x" && !o.notify &&
					slices.Equal(o.allow, []string{"10.0.0.0/8", "192.168.1.9"}) && o.allowFor == 90*time.Minute
			}},
		{name: "ssh options", args: []string{"--ssh-option", "ProxyJump=j", "--remote", "ssh://you@box:2222", "--ssh-option", "IdentityFile=k"},
			ok: func(h host, st *sshTarget) bool {
				return st.host == "you@box" && slices.Equal(st.sshArgs, []string{"-p", "2222", "-o", "ProxyJump=j", "-o", "IdentityFile=k"})
			}},
		{name: "herdr socket", args: []string{"--remote", "ssh://box/tmp/x.sock"}, ok: func(h host, _ *sshTarget) bool { return h.opts().sock == "/tmp/x.sock" }},
		{name: "herdr start", args: []string{"--remote", "ssh://box/tmp/x.sock", "--start"}, ok: func(h host, _ *sshTarget) bool { return h.opts().start }},
		{name: "herdr new", args: []string{"--remote", "ssh://box", "--new"}, ok: func(h host, _ *sshTarget) bool { return h.opts().temp }},
		{name: "local herdr socket", args: []string{"--herdr-socket", "/tmp/x.sock"}, ok: func(h host, st *sshTarget) bool { return st == nil && h.opts().sock == "/tmp/x.sock" }},
		{name: "herdr start needs a socket", args: []string{"--remote", "ssh://box", "--start"}, err: "--start"},
		{name: "herdr new with socket", args: []string{"--remote", "ssh://box/tmp/x.sock", "--new"}, err: "--new"},
		{name: "socket twice", args: []string{"--remote", "ssh://box/tmp/x.sock", "--herdr-socket", "/tmp/y.sock"}, err: "names the socket"},
		{name: "socket with colon", args: []string{"--remote", "ssh://box/tmp/a:b.sock"}, err: "without ':'"},
		{name: "relative socket", args: []string{"--remote", "ssh://box", "--herdr-socket", "x.sock"}, err: "absolute"},
		{name: "ip", args: []string{"--remote", "ssh://box", "--ip", "0.0.0.0"}, err: "--ip cannot"},
		{name: "listen", args: []string{"--listen=127.0.0.1:1", "--remote", "ssh://box"}, err: "--listen cannot"},
		{name: "ssh option alone", args: []string{"--ssh-option", "ProxyJump=j"}, err: "needs --remote"},
		{name: "bad url", args: []string{"--remote", "box"}, err: "ssh://"},
		{name: "empty url", args: []string{"--remote="}, err: "--remote needs a URL"},
		{name: "old ssh form", args: []string{"tmux", "ssh", "box"}, err: "herdrex tmux --remote ssh://HOST"},
		{name: "old ssh form with options", args: []string{"ssh", "-p", "2222", "box"}, err: "herdrex --remote ssh://HOST"},
		{name: "tmux", args: []string{"tmux", "--remote", "ssh://box", "-L", "work"}, ok: func(h host, _ *sshTarget) bool {
			o := h.(*tmuxOptions)
			return o.tmuxName == "work" && o.port == 17390
		}},
		{name: "tmux socket", args: []string{"tmux", "--remote", "ssh://box/tmp/t.sock"}, ok: func(h host, _ *sshTarget) bool { return h.(*tmuxOptions).tmuxSocket == "/tmp/t.sock" }},
		{name: "tmux socket and name", args: []string{"tmux", "--remote", "ssh://box/tmp/t.sock", "--tmux-name", "x"}, err: "--tmux-socket and --tmux-name"},
		{name: "hc", args: []string{"hc", "--remote", "ssh://box", "--hc-session", "dev"}, ok: func(h host, _ *sshTarget) bool {
			o := h.(*hcOptions)
			return o.hcSession == "dev" && o.port == 17389
		}},
		{name: "hc socket", args: []string{"hc", "--remote", "ssh://box/tmp/hc.sock"}, ok: func(h host, _ *sshTarget) bool { return h.(*hcOptions).hcSocket == "/tmp/hc.sock" }},
		{name: "hc new", args: []string{"hc", "--remote", "ssh://box", "--new"}, err: "cannot be used with --remote"},
		{name: "hc multi-host", args: []string{"hc", "--remote", "ssh://box", "--multi-host"}, err: "cannot be used with --remote"},
		{name: "hc connect", args: []string{"hc", "--remote", "ssh://box", "--connect"}, err: "cannot be used with --remote"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, st, err := parseHost(c.args...)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !c.ok(h, st) {
				t.Fatalf("got %+v, %+v", h, st)
			}
		})
	}
}

// runRemoteHerdrScript runs the remote status script the way a non-interactive
// SSH login would: HOME set, PATH reduced to the system directories. Only
// $HOME/.local/bin is searched, so a Herdr installed on this machine cannot leak in.
func runRemoteHerdrScript(t *testing.T, home string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", remoteHerdrScript([]string{"$HOME/.local/bin"}))
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return string(out) + stderr.String(), err
}

func TestRemoteHerdrScriptFindsHerdrOffPath(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\necho \"fake herdr $*\"\n"
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runRemoteHerdrScript(t, home)
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	if want := "fake herdr status --json"; strings.TrimSpace(out) != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestRemoteHerdrScriptReportsMissingHerdr(t *testing.T) {
	out, err := runRemoteHerdrScript(t, t.TempDir())
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 127 {
		t.Fatalf("err = %v, want exit status 127", err)
	}
	if !strings.Contains(out, "herdr not found") {
		t.Fatalf("output = %q, want a 'herdr not found' message", out)
	}
}

// fakeSSH records the ControlPath it is given and the mode of the directory
// that holds it in $SSH_LOG, then fails as ssh does when it cannot connect.
const fakeSSH = `#!/bin/sh
for a; do
  case $a in
  ControlPath=*) p=${a#ControlPath=}; printf '%s %s\n' "$(ls -ldL "$(dirname "$p")" | cut -c1-10)" "$p" >> "$SSH_LOG" ;;
  esac
done
exit 255
`

func TestSSHControlPathIsPrivate(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fakeSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "ssh.log")
	t.Setenv("SSH_LOG", log)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	cmd := command()
	cmd.SetArgs([]string{"--remote", "ssh://host", "--port", "47388", "--notify=false"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("herdrex --remote succeeded against an ssh that fails")
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	mode, controlPath, _ := strings.Cut(line, " ")
	if mode != "drwx------" {
		t.Errorf("ControlPath %s is in a directory with mode %s, want drwx------", controlPath, mode)
	}
	// ssh expands %C to 40 hex digits and first binds the path with a
	// 17-byte suffix; sun_path holds 104 bytes on macOS, the NUL included.
	if n := len(strings.ReplaceAll(controlPath, "%C", strings.Repeat("0", 40))) + 17; n > 103 {
		t.Errorf("ControlPath %s is %d bytes when ssh binds it, want at most 103", controlPath, n)
	}
	if _, err := os.Stat(filepath.Dir(controlPath)); !os.IsNotExist(err) {
		t.Errorf("ControlPath directory %s is still there after herdrex --remote: %v", filepath.Dir(controlPath), err)
	}
}
