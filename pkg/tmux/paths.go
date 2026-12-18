// Package tmux drives a tmux server through its command line and control
// mode. It knows nothing of Rex.
package tmux

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Target names the tmux server to talk to.
type Target struct {
	Bin        string // defaults to "tmux"
	SocketPath string // -S path
	SocketName string // -L name
	// Via runs tmux through another command, such as ssh HOST: tmux's
	// command line, quoted for sh, is appended to it as one argument.
	Via []string
}

// command is the process that runs tmux with args, after BaseArgs.
func (t Target) command(ctx context.Context, args ...string) *exec.Cmd {
	return t.exec(ctx, append(append([]string{t.bin()}, t.BaseArgs()...), args...)...)
}

// exec is the process that runs argv where tmux runs: here, or through Via.
// A nil ctx gives a process that only Kill ends.
func (t Target) exec(ctx context.Context, argv ...string) *exec.Cmd {
	if len(t.Via) > 0 {
		quoted := make([]string, len(argv))
		// A login shell other than sh, such as fish or csh, reads quotes
		// otherwise: a line with an argument of any byte but these goes in
		// base64, which every shell passes on as it is, to a sh.
		plain := true
		for i, a := range argv {
			if strings.IndexFunc(a, func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
			}) >= 0 {
				plain = false
			}
			quoted[i] = ShellQuote(a)
		}
		line := strings.Join(quoted, " ")
		if !plain {
			b64 := base64.StdEncoding.EncodeToString([]byte("exec " + line))
			line = `sh -c 'eval "$(printf %s ` + b64 + ` | base64 -d)"'`
		}
		argv = append(slices.Clip(t.Via), line)
	}
	var cmd *exec.Cmd
	if ctx == nil {
		cmd = exec.Command(argv[0], argv[1:]...)
	} else {
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
	}
	cmd.Env = CleanEnv(os.Environ())
	return cmd
}

// ResolveTarget picks the server: an explicit socket path, an explicit socket
// name, the socket of the tmux this process runs in ($TMUX), else tmux's
// default socket.
func ResolveTarget(socketPath, socketName string) Target {
	switch {
	case socketPath != "":
		return Target{SocketPath: filepath.Clean(socketPath)}
	case socketName != "":
		return Target{SocketName: socketName}
	}
	if env := os.Getenv("TMUX"); env != "" {
		if sock, _, _ := strings.Cut(env, ","); sock != "" {
			return Target{SocketPath: filepath.Clean(sock)}
		}
	}
	return Target{SocketName: "default"}
}

func (t Target) bin() string { return cmp.Or(t.Bin, "tmux") }

// BaseArgs are the arguments every tmux invocation starts with. -u makes
// tmux write UTF-8 even when the locale does not say so, as in a daemon.
func (t Target) BaseArgs() []string {
	args := []string{"-u"}
	switch {
	case t.SocketPath != "":
		args = append(args, "-S", t.SocketPath)
	case t.SocketName != "":
		args = append(args, "-L", t.SocketName)
	}
	return args
}

// Label describes the server for logs and the bridge registry.
func (t Target) Label() string {
	if t.SocketPath != "" {
		return t.SocketPath
	}
	return cmp.Or(t.SocketName, "default")
}

// CleanEnv returns base without the variables that tie a process to an outer
// tmux, so commands never reach or nest inside it.
func CleanEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ShellQuote quotes s as one word for /bin/sh.
func ShellQuote(s string) string {
	if s != "" && !strings.HasPrefix(s, "=") && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%,=:", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// MinVersion is the oldest tmux this package drives: 3.2 added -N, which
// keeps a command from starting a server, and attach-session -f.
const MinVersion = "3.2"

// CheckVersion fails when tmux -V at t reports a version older than
// MinVersion. A version it cannot read, such as a build from master, passes.
func CheckVersion(ctx context.Context, t Target) error {
	out, err := t.exec(ctx, t.bin(), "-V").CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux -V: %v: %s", err, strings.TrimSpace(string(out)))
	}
	v := strings.TrimSpace(string(out))
	if older(strings.TrimPrefix(strings.TrimPrefix(v, "tmux "), "next-"), MinVersion) {
		return fmt.Errorf("%s is too old: herdrex needs tmux %s or newer", v, MinVersion)
	}
	return nil
}

// parseVersion reads a version such as "3.1c" or "1.8".
func parseVersion(s string) (major, minor int, ok bool) {
	maj, min, found := strings.Cut(s, ".")
	if !found {
		return 0, 0, false
	}
	min = strings.TrimRightFunc(min, func(r rune) bool { return r < '0' || r > '9' })
	x, err1 := strconv.Atoi(maj)
	y, err2 := strconv.Atoi(min)
	return x, y, err1 == nil && err2 == nil
}

// older says whether version a, such as "3.1c" or "1.8", is older than b.
func older(a, b string) bool {
	am, an, ok1 := parseVersion(a)
	bm, bn, ok2 := parseVersion(b)
	if !ok1 || !ok2 {
		return false
	}
	return am < bm || am == bm && an < bn
}
