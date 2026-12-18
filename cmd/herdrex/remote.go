package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// sshTarget is the destination of herdrex NAME ssh, with ssh's own options.
type sshTarget struct {
	sshArgs []string
	host    string
}

// parseHostSSH splits args into h's flags, which are parsed into h, and ssh's
// options and destination, which are kept in order for ssh. h's flags are
// spelled long; a short option is ssh's.
func parseHostSSH(h host, args []string) (t sshTarget, err error) {
	fs := pflag.NewFlagSet("herdrex "+h.info().name+" ssh", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sshFlags(fs, h)

	valueOptions := "BbcDEeFikJLlmOoQpRSWw"
	var own []string
	args = rewriteLAN(args)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, _, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		switch f := fs.Lookup(name); {
		case arg == "--":
			i++
			if i == len(args) {
				return t, fmt.Errorf("SSH destination is required")
			}
			if t.host != "" {
				return t, fmt.Errorf("remote commands are not supported")
			}
			t.host = args[i]
		case strings.HasPrefix(arg, "--") && f != nil:
			own = append(own, arg)
			if !hasValue && f.NoOptDefVal == "" { // the value is the next argument
				i++
				if i == len(args) {
					return t, fmt.Errorf("%s needs a value", arg)
				}
				own = append(own, args[i])
			}
		case strings.HasPrefix(arg, "--"):
			return t, fmt.Errorf("unknown flag %s for herdrex %s ssh", name, h.info().name)
		case strings.HasPrefix(arg, "-"):
			if t.host != "" {
				return t, fmt.Errorf("SSH options must come before the destination; %q came after it", arg)
			}
			if len(arg) < 2 {
				return t, fmt.Errorf("invalid SSH option %q", arg)
			}
			needsValue, err := sshShortOptions(arg, valueOptions)
			if err != nil {
				return t, err
			}
			t.sshArgs = append(t.sshArgs, arg)
			if needsValue {
				i++
				if i == len(args) {
					return t, fmt.Errorf("SSH option %q needs a value", arg)
				}
				t.sshArgs = append(t.sshArgs, args[i])
			}
		default:
			if t.host != "" {
				return t, fmt.Errorf("remote commands are not supported; put SSH options before the destination")
			}
			t.host = arg
		}
	}
	if t.host == "" {
		return t, fmt.Errorf("SSH destination is required")
	}
	if strings.HasPrefix(t.host, "-") {
		return t, fmt.Errorf("SSH destination must not start with '-'")
	}
	if err := fs.Parse(own); err != nil {
		return t, err
	}
	h.opts().autoPort = !fs.Changed("port")
	if fs.Changed("ip") || fs.Changed("listen") {
		return t, fmt.Errorf("--ip and --listen are not supported by herdrex ssh: it serves on 127.0.0.1, and on the addresses --ts and --lan add")
	}
	return t, h.check(fs, true)
}

// sshShortOptions reads arg, one argument of ssh short options such as -vN or
// -p2222, as ssh's getopt does: the option letters in turn, until one in
// valueOptions, which takes the rest of arg as its value or, when nothing is
// left, the next argument. needsNext says it is the next argument. It refuses
// -f and -N, which would detach or idle the connection that is the tunnel.
func sshShortOptions(arg, valueOptions string) (needsNext bool, err error) {
	for i, c := range arg[1:] {
		switch {
		case c == 'f':
			return false, fmt.Errorf("SSH option -f cannot be used because the tunnel must remain attached")
		case c == 'N':
			return false, fmt.Errorf("Herdrex manages SSH option -N itself")
		case strings.ContainsRune(valueOptions, c):
			return i+2 == len(arg), nil
		}
	}
	return false, nil
}

// remote is an SSH destination that a backend runs its commands on. They
// share one master connection: the user's own when their SSH config gives
// the host a ControlPath, else a private one, which close ends.
type remote struct {
	ssh  string   // path of the ssh binary
	base []string // ssh options, ending with the ControlPath ones of a private master
	args []string // the ssh options the user gave
	host string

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
func openRemote(host string, sshArgs []string) (*remote, error) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("find ssh: %w", err)
	}
	keepAlive := []string{"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}
	r := &remote{ssh: sshPath, args: sshArgs, host: host}
	if userControlPath(sshPath, sshArgs, host) {
		log.Printf("herdrex ssh: using the SSH master connection that your SSH config sets up for %s", host)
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

// userControlPath says whether the user's SSH config, as ssh -G reads it with
// sshArgs, gives host a ControlPath.
func userControlPath(sshPath string, sshArgs []string, host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, sshPath, append(slices.Clone(sshArgs), "-G", host)...).Output()
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "controlpath "); ok {
			return v != "none"
		}
	}
	return false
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
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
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
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.command(ctx, "uname -n").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// files are the host's files, where uploads go and downloads come from.
func (r *remote) files() backend.Files {
	return sshUploads{ssh: r.ssh, base: r.base, host: r.host}
}
