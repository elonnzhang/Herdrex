package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// sshTarget is the destination of --remote, with ssh's own options.
type sshTarget struct {
	sshArgs []string
	host    string // [USER@]HOST, as ssh takes it
	dest    string // [USER@]HOST[:PORT]: host, and the port when one is given, to tell bridges apart
	name    string // [USER@]HOST[:PORT][/SOCKET] as given, for herdrex ls
}

// remoteUsage is how --remote is written, as Rex writes an ssh:// endpoint.
const remoteUsage = "ssh://[USER@]HOST[:PORT][/SOCKET]"

// parseRemote reads --remote and the --ssh-option values. socket is the
// URL's path, the backend's socket on HOST; "" when there is none.
func parseRemote(raw string, sshOptions []string) (t sshTarget, socket string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return t, "", fmt.Errorf("--remote %q must be written as %s: %w", raw, remoteUsage, err)
	}
	host := u.Hostname()
	switch {
	case u.Scheme != "ssh" || u.Opaque != "" || host == "":
		return t, "", fmt.Errorf("--remote %q must be written as %s", raw, remoteUsage)
	case strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "["):
		return t, "", fmt.Errorf("--remote %q must put an IPv6 address in brackets, as in ssh://[2001:db8::1]:2222", raw)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return t, "", fmt.Errorf("--remote %q must not include a query or fragment", raw)
	case strings.HasSuffix(u.Host, ":"):
		return t, "", fmt.Errorf("--remote %q has an empty port after ':'", raw)
	case strings.HasPrefix(host, "-"):
		return t, "", fmt.Errorf("--remote %q: HOST must not start with '-'", raw)
	}
	if u.User != nil {
		user := u.User.Username()
		if _, ok := u.User.Password(); ok {
			return t, "", fmt.Errorf("--remote %q must not include a password; ssh asks for one", raw)
		}
		if user == "" {
			return t, "", fmt.Errorf("--remote %q has an empty user before @", raw)
		}
		if strings.HasPrefix(user, "-") { // ssh would read USER@HOST as an option
			return t, "", fmt.Errorf("--remote %q: USER must not start with '-'", raw)
		}
		host = user + "@" + host
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return t, "", fmt.Errorf("--remote %q: port %s: want 1 to 65535", raw, p)
		}
		t.sshArgs = append(t.sshArgs, "-p", p)
	}
	for _, o := range sshOptions {
		if err := checkSSHOption(o); err != nil {
			return t, "", err
		}
		t.sshArgs = append(t.sshArgs, "-o", o)
	}
	if u.Path != "/" {
		socket = u.Path
	}
	t.host, t.dest, t.name = host, host, u.Host
	if u.Port() != "" {
		t.dest = strings.TrimSuffix(host, u.Hostname()) + u.Host
	}
	if u.User != nil {
		t.name = u.User.String() + "@" + u.Host
	}
	if socket != "" {
		t.name += u.EscapedPath()
	}
	return t, socket, nil
}

// checkSSHOption checks one --ssh-option, KEY=VALUE or KEY VALUE as ssh -o
// takes it. It refuses the options that would detach or idle the connection
// that the backend's commands run on, or give them a command of their own.
func checkSSHOption(o string) error {
	o = strings.TrimSpace(o)
	i := strings.IndexAny(o, "= \t")
	if i <= 0 {
		return fmt.Errorf("--ssh-option %q must be KEY=VALUE, as ssh -o takes it", o)
	}
	switch key := o[:i]; strings.ToLower(key) {
	case "forkafterauthentication", "sessiontype", "stdinnull", "remotecommand", "requesttty":
		return fmt.Errorf("--ssh-option %s cannot be used: herdrex runs its own commands over the connection", key)
	}
	return nil
}

// remoteTarget reads --remote and --ssh-option into the destination; nil
// without --remote. A socket in the URL goes into the backend's socket flag,
// and the default --port moves up by sshPortOffset.
func remoteTarget(f *pflag.FlagSet, h host, raw string, sshOptions []string) (*sshTarget, error) {
	if raw == "" {
		if f.Changed("remote") {
			return nil, fmt.Errorf("--remote needs a URL, %s", remoteUsage)
		}
		if f.Changed("ssh-option") {
			return nil, fmt.Errorf("--ssh-option needs --remote")
		}
		return nil, nil
	}
	t, socket, err := parseRemote(raw, sshOptions)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"ip", "listen"} {
		if f.Changed(name) {
			return nil, fmt.Errorf("--%s cannot be used with --remote: a remote backend is served on 127.0.0.1, and on the addresses --ts and --lan add", name)
		}
	}
	in := h.info()
	if socket != "" {
		if f.Changed(in.socketFlag) {
			return nil, fmt.Errorf("--remote %s names the socket already; drop --%s", raw, in.socketFlag)
		}
		if err := f.Set(in.socketFlag, socket); err != nil {
			return nil, err
		}
	}
	if !f.Changed("port") {
		h.opts().port = in.port + sshPortOffset
	}
	return &t, nil
}

// remote is an SSH destination that a backend runs its commands on. They
// share one master connection: the user's own when their SSH config gives
// the host a ControlPath, else a private one, which close ends.
type remote struct {
	ssh  string   // path of the ssh binary
	base []string // ssh options, ending with the ControlPath ones of a private master
	args []string // the ssh options the user gave
	host string
	dest string // host with its port, as sshTarget.dest; "" means host

	releaseDir func() // nil with the user's own master
	dir        string
}

// remoteDirs are where Herdr, hc and tmux are usually installed. A
// non-interactive SSH command gets a bare PATH (zsh reads neither .zshrc nor
// .zprofile for it), so these are appended to PATH, after the user's own
// entries so those still win.
var remoteDirs = []string{
	"$HOME/.local/bin",
	"$HOME/.cargo/bin",
	"$HOME/bin",
	"/opt/homebrew/bin",
	"/usr/local/bin",
}

// remotePath is the sh line that puts remoteDirs on the end of PATH.
func remotePath() string {
	return `PATH="$PATH:` + strings.Join(remoteDirs, ":") + `"; export PATH; `
}

// openRemote prepares the master connection to host that every command
// shares. A host whose SSH config sets a ControlPath keeps it: its master may
// be the only way in, as through a relay that wants each new connection
// authenticated by hand.
func openRemote(host, dest string, sshArgs []string) (*remote, error) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("find ssh: %w", err)
	}
	keepAlive := []string{"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}
	r := &remote{ssh: sshPath, args: sshArgs, host: host, dest: dest}
	if runtime.GOOS == "windows" {
		// Windows OpenSSH does not support ControlMaster/ControlPersist.
		r.base = append(slices.Clone(sshArgs), keepAlive...)
		return r, nil
	}
	if userControlPath(sshPath, sshArgs, host) {
		log.Printf("herdrex: using the SSH master connection that your SSH config sets up for %s", host)
		r.base = append(slices.Clone(sshArgs), keepAlive...)
		return r, nil
	}
	// A private directory in /tmp, not $TMPDIR: the control socket's path,
	// with %C and the suffix ssh adds while binding it, must fit in sun_path.
	if r.dir, r.releaseDir, err = util.LockDir("herdrex-ssh-", rand.Text()); err != nil {
		return nil, fmt.Errorf("SSH control directory: %w", err)
	}
	r.base = append(append(slices.Clone(sshArgs), keepAlive...),
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=600",
		"-o", "ControlPath="+filepath.Join(r.dir, "%C"),
		"-o", "StreamLocalBindUnlink=yes", // read by the master, which binds the forwards
	)
	return r, nil
}

// userControlPath says whether the user's SSH config gives host a usable
// ControlMaster/ControlPersist master (or an already running master socket).
// A bare ControlPath with ControlMaster=no and no running master would make
// every RPC open a new SSH connection, so openRemote sets up a private master
// in that case.
func userControlPath(sshPath string, sshArgs []string, host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, sshPath, append(slices.Clone(sshArgs), "-G", host)...).Output()
	if err != nil {
		return false
	}
	var cpath, cmaster, cpersist string
	for line := range strings.Lines(string(out)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "controlpath":
			cpath = v
		case "controlmaster":
			cmaster = strings.ToLower(v)
		case "controlpersist":
			cpersist = strings.ToLower(v)
		}
	}
	if cpath == "" || strings.EqualFold(cpath, "none") {
		return false
	}
	if cmaster != "" && cmaster != "no" && cmaster != "false" &&
		cpersist != "" && cpersist != "no" && cpersist != "false" && cpersist != "0" {
		return true
	}
	return exec.CommandContext(ctx, sshPath, append(slices.Clone(sshArgs), "-O", "check", host)...).Run() == nil
}

// close ends the private master connection, which ControlPersist would
// keep. The user's own master stays.
func (r *remote) close(context.Context) error {
	if r.releaseDir == nil {
		return nil
	}
	_ = exec.Command(r.ssh, append(slices.Clone(r.base), "-O", "exit", r.host)...).Run()
	r.releaseDir()
	return os.RemoveAll(r.dir)
}

// command runs script with sh on the host, with args as $1, $2 and so on,
// and remoteDirs on PATH. A nil ctx gives a command that only Kill ends.
func (r *remote) command(ctx context.Context, script string, args ...string) *exec.Cmd {
	argv := append(append([]string{}, r.base...), "-T", r.host, util.RemoteCommand(remotePath()+script, args...))
	if ctx == nil {
		return exec.Command(r.ssh, argv...)
	}
	return exec.CommandContext(ctx, r.ssh, argv...)
}

// shellWord is s as one word of a POSIX command line, quoted only when it
// needs to be.
func shellWord(s string) string {
	if s != "" && !strings.HasPrefix(s, "=") && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return s
	}
	return util.ShellQuote(s)
}

// shellWords joins words into a POSIX command line.
func shellWords(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = shellWord(w)
	}
	return strings.Join(quoted, " ")
}

// attachCommand is the command line that runs script on the host in a
// terminal, for the user to type here: ssh -t with the options they gave
// herdrex, and remoteDirs on PATH.
func (r *remote) attachCommand(script string) string {
	parts := []string{"ssh"}
	for _, a := range r.args {
		parts = append(parts, shellWord(a))
	}
	return strings.Join(append(parts, "-t", shellWord(r.host), util.ShellQuote(remotePath()+script)), " ")
}

// via is the command that runs a command line on the host, which is appended
// to it as one argument, quoted for sh: ssh HOST sh -c 'PATH=...; exec "$@"' sh.
func (r *remote) via() []string {
	v := append([]string{r.ssh}, r.base...)
	return append(v, "-T", r.host, util.RemoteCommand(remotePath()+`exec "$@"`))
}

// hostname is the name the host gives itself, as uname -n prints it; "" when
// that fails.
func (r *remote) hostname(ctx context.Context) string {
	return r.probe(ctx, `printf '\nherdrex-uname:%s\n' "$(uname -n)"`, "herdrex-uname:")
}

// remotePATH returns the remote host's PATH (with remoteDirs appended), or ""
// when probing fails.
func (r *remote) remotePATH(ctx context.Context) string {
	return r.probe(ctx, `printf '\nherdrex-path:%s\n' "$PATH"`, "herdrex-path:")
}

// probe runs script, which prints its answer on a line after mark, and
// returns that answer; "" when it fails or prints no such line.
func (r *remote) probe(ctx context.Context, script, mark string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.command(ctx, script).Output()
	if err != nil {
		return ""
	}
	return markedLine(string(out), mark)
}

// markedLine is the rest of the last line of out that starts with mark,
// trimmed, skipping whatever a login banner or MOTD printed before it; ""
// when there is none.
func markedLine(out, mark string) string {
	found := ""
	for line := range strings.Lines(out) {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), mark); ok {
			found = strings.TrimSpace(v)
		}
	}
	return found
}

// id is the destination that names this host in lock paths, server IDs and
// messages: [USER@]HOST, with :PORT when --remote gave one, so two ports of
// one address are two hosts.
func (r *remote) id() string { return cmp.Or(r.dest, r.host) }

// files are the host's files, where uploads go and downloads come from.
func (r *remote) files() backend.Files {
	return sshUploads{ssh: r.ssh, base: r.base, host: r.host}
}
