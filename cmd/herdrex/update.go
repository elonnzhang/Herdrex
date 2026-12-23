package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/util"
	"github.com/spf13/cobra"
)

// The ways herdrex is installed, which the README documents, and the commands
// that bring each one to the latest release.
const (
	channelBrew   = "brew"
	channelGo     = "go"
	channelScript = "script" // install.sh, which downloads a GitHub Release

	// The latest release redirects to its tag; install.sh is fetched from
	// that tag, so a commit on main never runs on a user's machine.
	latestReleaseURL = "https://github.com/elonnzhang/Herdrex/releases/latest"
	installScriptAt  = "https://raw.githubusercontent.com/elonnzhang/Herdrex/$tag/install.sh"

	brewFormula = "elonnzhang/tap/herdrex"
	goPackage   = "github.com/elonnzhang/herdrex/cmd/herdrex@latest"
)

// updateSteps are the commands that update herdrex through channel, run in
// order, and the programs they need. installDir is where the running binary
// is, which install.sh is told to replace.
func updateSteps(channel, installDir string) (steps [][]string, needs []string, ok bool) {
	switch channel {
	case channelBrew:
		return [][]string{{"brew", "update"}, {"brew", "upgrade", brewFormula}}, []string{"brew"}, true
	case channelGo:
		return [][]string{{"go", "install", goPackage}}, []string{"go"}, true
	case channelScript:
		run := strings.Join([]string{
			`tag=$(curl -fsSLI -o /dev/null -w '%{url_effective}' ` + util.ShellQuote(latestReleaseURL) + `) || exit 1`,
			`tag=${tag##*/}`,
			`case $tag in v[0-9]*) ;; *) echo "no herdrex release found at ` + latestReleaseURL + `" >&2; exit 1 ;; esac`,
			`case $tag in *[!A-Za-z0-9.+-]*) echo "unexpected release tag $tag" >&2; exit 1 ;; esac`,
			`script=$(curl -fsSL "` + installScriptAt + `") || exit 1`,
			`HERDREX_VERSION=$tag HERDREX_INSTALL_DIR=` + util.ShellQuote(installDir) + ` HERDREX_NO_RESTART=1`,
			`export HERDREX_VERSION HERDREX_INSTALL_DIR HERDREX_NO_RESTART`,
			`printf '%s\n' "$script" | sh`,
		}, "; ")
		return [][]string{{"sh", "-c", run}}, []string{"sh", "curl"}, true
	}
	return nil, nil, false
}

// scriptMarker is the file install.sh writes with the path of the binary it
// installed; it is $XDG_STATE_HOME/herdrex/install-path there too.
func scriptMarker(home string) string {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "herdrex", "install-path")
}

// detectChannel says how the herdrex binary at exe was installed, or "" when
// it cannot tell (a go build, a copied file). resolved is exe with symlinks
// followed: Homebrew links its bin directory to the Cellar. gobin and gopath
// are $GOBIN and $GOPATH; home is the user's home directory; script is the
// path install.sh recorded, or "".
func detectChannel(exe, resolved, gobin, gopath, home, script string) string {
	if strings.Contains(filepath.ToSlash(resolved), "/Cellar/herdrex/") {
		return channelBrew
	}
	if script != "" && exe == script {
		return channelScript
	}
	dir := filepath.Dir(exe)
	switch {
	case gobin != "":
		if dir == filepath.Clean(gobin) {
			return channelGo
		}
	default:
		gopaths := filepath.SplitList(gopath)
		if len(gopaths) == 0 && home != "" {
			gopaths = []string{filepath.Join(home, "go")}
		}
		for _, p := range gopaths {
			if dir == filepath.Join(p, "bin") {
				return channelGo
			}
		}
	}
	return ""
}

// installedChannel detects the channel of the running binary.
func installedChannel() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		resolved = exe
	}
	home, _ := os.UserHomeDir()
	var script string
	if data, err := os.ReadFile(scriptMarker(home)); err == nil {
		script = strings.TrimSpace(string(data))
	}
	return detectChannel(exe, resolved, os.Getenv("GOBIN"), os.Getenv("GOPATH"), home, script), nil
}

// runStep runs one update command with its output on out. It is a variable so
// tests can stand in for brew and go.
var runStep = func(ctx context.Context, argv []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, out
	return cmd.Run()
}

// lookPath finds a command on PATH; a variable for tests.
var lookPath = exec.LookPath

// stopDaemonBridge, startDaemonBridge, postUpdateRestart and inspectProcessCmd
// are variables so tests can verify daemon restarts without touching live
// processes.
var (
	stopDaemonBridge  = registry.Stop
	startDaemonBridge = defaultStartDaemonBridge
	postUpdateRestart = defaultPostUpdateRestart
	inspectProcessCmd = defaultInspectProcessCmd
)

// defaultPostUpdateRestart delegates restarting running daemons to the newly
// updated binary (`<newBin> restart --outdated --quiet-empty`) when supported,
// so future releases always run their own latest restart logic; it falls back
// to in-process restartDaemons for --dry-run or older binaries without `restart`.
func defaultPostUpdateRestart(ctx context.Context, regDir, newBin string, dryRun bool, out io.Writer) error {
	if !dryRun && newBin != "" {
		// Probe with --quiet-empty --dry-run: pre-0.2.2 binaries fail flag
		// parsing (unlike --help, which root cobra accepts before Args checks).
		probe := exec.CommandContext(ctx, newBin, "restart", "--quiet-empty", "--dry-run")
		probe.Env = filterDaemonEnv(os.Environ())
		if probe.Run() == nil {
			cmd := exec.CommandContext(ctx, newBin, "restart", "--outdated", "--quiet-empty")
			cmd.Env = filterDaemonEnv(os.Environ())
			cmd.Stdout = out
			cmd.Stderr = out
			return cmd.Run()
		}
	}
	return restartDaemons(ctx, regDir, newBin, dryRun, out)
}

// defaultInspectProcessCmd reads the live command line of pid so pre-0.2.2
// records without Args can be checked for --start/--new and unrecorded flags.
// On Linux, /proc/<pid>/cmdline gives exact NUL-separated argv; on macOS and
// other Unixes, ps -ww -o command= provides the command line.
func defaultInspectProcessCmd(pid int) (exactArgs []string, cmdline string, ok bool) {
	if pid <= 0 {
		return nil, "", false
	}
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil && len(b) > 0 {
		b = bytes.TrimRight(b, "\x00")
		if len(b) > 0 {
			parts := strings.Split(string(b), "\x00")
			if len(parts) > 0 {
				return parts[1:], strings.Join(parts, " "), true
			}
		}
	}
	out, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return nil, "", false
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return nil, "", false
	}
	return nil, line, true
}

func defaultStartDaemonBridge(ctx context.Context, bin string, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = filterDaemonEnv(os.Environ())
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func filterDaemonEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, readyEnv+"=") ||
			strings.HasPrefix(kv, daemonLogEnv+"=") ||
			strings.HasPrefix(kv, daemonLANSelectionEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// brewBinFromCellar maps a Homebrew Cellar path (/.../Cellar/herdrex/<ver>/bin/herdrex)
// back to the stable <prefix>/bin/herdrex symlink when it exists.
func brewBinFromCellar(exe string, exists func(string) bool) string {
	slash := filepath.ToSlash(exe)
	if idx := strings.Index(slash, "/Cellar/herdrex/"); idx > 0 {
		candidate := filepath.Join(filepath.FromSlash(slash[:idx]), "bin", "herdrex")
		if exists(candidate) {
			return candidate
		}
	}
	return ""
}

func canonicalBinPath(p string) string {
	if p == "" {
		return ""
	}
	if brew := brewBinFromCellar(p, fileExists); brew != "" {
		return filepath.Clean(brew)
	}
	return filepath.Clean(p)
}

func normalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// updatedBinary returns the path of the newly updated herdrex binary for
// channel. For Homebrew installs, os.Executable() may point into a Cellar
// directory that brew upgrade removes, so it resolves back to <prefix>/bin/herdrex.
func updatedBinary(channel, exe, installDir string) string {
	home, _ := os.UserHomeDir()
	return resolveUpdatedBinary(channel, exe, installDir, os.Getenv("GOBIN"), os.Getenv("GOPATH"), home, fileExists, lookPath)
}

func herdrexBinName() string {
	if runtime.GOOS == "windows" {
		return "herdrex.exe"
	}
	return "herdrex"
}

func resolveUpdatedBinary(channel, exe, installDir, gobin, gopath, home string, exists func(string) bool, look func(string) (string, error)) string {
	binName := herdrexBinName()
	switch channel {
	case channelBrew:
		if candidate := brewBinFromCellar(exe, exists); candidate != "" {
			return candidate
		}
		if exe != "" && exists(exe) {
			return exe
		}
		if p, err := look(binName); err == nil {
			return p
		}
		return exe
	case channelScript:
		if installDir != "" {
			return filepath.Join(installDir, binName)
		}
		return exe
	case channelGo:
		if gobin != "" {
			candidate := filepath.Join(filepath.Clean(gobin), binName)
			if exists(candidate) {
				return candidate
			}
		} else {
			if exe != "" && detectChannel(exe, exe, "", gopath, home, "") == channelGo && exists(exe) {
				return exe
			}
			gopaths := filepath.SplitList(gopath)
			if len(gopaths) == 0 && home != "" {
				gopaths = []string{filepath.Join(home, "go")}
			}
			for _, p := range gopaths {
				candidate := filepath.Join(p, "bin", binName)
				if exists(candidate) {
					return candidate
				}
			}
		}
		if p, err := look(binName); err == nil {
			return p
		}
		return exe
	}
	return exe
}

// applyAllowUntil prevents an automatic restart from silently re-opening an
// expired --allow-for LAN admission window (or extending an active one).
func applyAllowUntil(args []string, allowUntil, now time.Time) []string {
	if allowUntil.IsZero() {
		return args
	}
	rem := allowUntil.Sub(now)
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if rem <= 0 {
			if a == "--allow" || a == "--allow-for" {
				i++ // skip flag value
				continue
			}
			if strings.HasPrefix(a, "--allow=") || strings.HasPrefix(a, "--allow-for=") {
				continue
			}
			out = append(out, a)
			continue
		}
		dur := max(rem.Truncate(time.Millisecond), time.Millisecond).String()
		if a == "--allow-for" {
			out = append(out, "--allow-for", dur)
			i++
			continue
		}
		if strings.HasPrefix(a, "--allow-for=") {
			out = append(out, "--allow-for="+dur)
			continue
		}
		out = append(out, a)
	}
	return out
}

// restartArgs returns the CLI arguments to restart a background daemon bridge.
// Bridges recorded by newer versions store their normalized Args directly; for
// legacy pre-upgrade records without Args, it reconstructs them best-effort.
func restartArgs(r registry.Record) []string {
	if len(r.Args) > 0 {
		return applyAllowUntil(slices.Clone(r.Args), r.AllowUntil, time.Now())
	}
	var args []string
	switch r.Backend {
	case registry.BackendHC:
		args = append(args, "hc")
	case registry.BackendTmux:
		args = append(args, "tmux")
	}
	if r.SSHHost != "" {
		args = append(args, "--remote", "ssh://"+r.SSHHost)
		switch r.Backend {
		case registry.BackendHC:
			if _, sess, ok := strings.Cut(r.HerdrSocket, ":connect:"); ok && sess != "" && sess != "default" {
				args = append(args, "--hc-session", sess)
			}
		case registry.BackendTmux:
			if !strings.Contains(r.SSHHost, "/") {
				if _, after, ok := strings.Cut(r.HerdrSocket, ":"); ok && after != "" && !strings.HasPrefix(after, "/") && after != "default" {
					args = append(args, "--tmux-name", after)
				}
			}
		}
	} else {
		switch r.Backend {
		case registry.BackendHC:
			if sess, ok := strings.CutPrefix(r.HerdrSocket, "connect:"); ok {
				args = append(args, "--connect")
				if sess != "" && sess != "default" {
					args = append(args, "--hc-session", sess)
				}
			} else if r.HerdrSocket != "" {
				args = append(args, "--hc-socket", r.HerdrSocket)
			}
		case registry.BackendTmux:
			if strings.HasPrefix(r.HerdrSocket, "/") {
				args = append(args, "--tmux-socket", r.HerdrSocket)
			} else if r.HerdrSocket != "" {
				args = append(args, "--tmux-name", r.HerdrSocket)
			}
		default:
			if r.HerdrSocket != "" {
				args = append(args, "--herdr-socket", r.HerdrSocket)
			}
		}
	}

	if len(r.URLs) > 0 && strings.HasPrefix(r.URLs[0], "unix:") {
		args = append(args, "--listen", r.URLs[0])
	} else if len(r.URLs) > 0 {
		var port uint16
		var loopbackIP netip.Addr
		var hasTS bool
		var lanIPs []netip.Addr
		for _, u := range r.URLs {
			ap, ok := urlAddr(u)
			if !ok {
				continue
			}
			if port == 0 {
				port = ap.Port()
			}
			addr := ap.Addr()
			switch {
			case addr.IsLoopback():
				if !loopbackIP.IsValid() {
					loopbackIP = addr
				}
			case util.Tailscale(addr):
				hasTS = true
			default:
				lanIPs = append(lanIPs, addr)
			}
		}
		if r.SSHHost == "" {
			if loopbackIP.IsValid() {
				if loopbackIP.String() != "127.0.0.1" {
					args = append(args, "--ip", loopbackIP.String())
				}
				if hasTS {
					args = append(args, "--ts")
				}
				for _, lip := range lanIPs {
					args = append(args, "--lan="+lip.String())
				}
			} else if ap, ok := urlAddr(r.URLs[0]); ok {
				args = append(args, "--ip", ap.Addr().String())
				if hasTS && !util.Tailscale(ap.Addr()) {
					args = append(args, "--ts")
				}
				for _, lip := range lanIPs {
					args = append(args, "--lan="+lip.String())
				}
			}
		} else {
			if hasTS {
				args = append(args, "--ts")
			}
			for _, lip := range lanIPs {
				args = append(args, "--lan="+lip.String())
			}
		}
		if port > 0 {
			args = append(args, "--port", strconv.Itoa(int(port)))
		}
	}

	args = append(args, "--daemon")
	if r.Log != "" {
		args = append(args, "--log", r.Log)
	}
	return args
}

func firstBridgeLabel(r registry.Record) string {
	if len(r.URLs) > 0 {
		return r.URLs[0]
	}
	return r.HerdrSocket
}

func parseDaemonPID(output string) int {
	const marker = "in the background as pid "
	idx := strings.Index(output, marker)
	if idx < 0 {
		return 0
	}
	rest := output[idx+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	pid, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0
	}
	return pid
}

// restartBinaryPath returns the binary path `herdrex restart` should launch for
// restarted daemons. For Homebrew installs where os.Executable() points into
// /Cellar/herdrex/<ver>/bin/herdrex, it prefers the stable <prefix>/bin/herdrex
// symlink when present.
func restartBinaryPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if candidate := brewBinFromCellar(exe, fileExists); candidate != "" {
		return candidate, nil
	}
	return exe, nil
}

// inspectLegacyDaemon inspects a live pre-0.2.2 daemon process (len(r.Args)==0)
// to detect --start/--new server ownership and flags not captured in legacy
// records before deciding whether it is safe to stop and restart.
func inspectLegacyDaemon(r registry.Record) (args []string, ownsServer bool, skipReason string) {
	exactArgs, cmdline, ok := inspectProcessCmd(r.PID)
	if !ok {
		return nil, false, "cannot inspect flags of pre-0.2.2 daemon"
	}
	tokens := exactArgs
	if len(tokens) == 0 {
		fields := strings.Fields(cmdline)
		if len(fields) > 1 {
			tokens = fields[1:]
		}
	}
	for _, tok := range tokens {
		if tok == "--" {
			break
		}
		if tok == "--start" || strings.HasPrefix(tok, "--start=") ||
			tok == "--new" || strings.HasPrefix(tok, "--new=") {
			return nil, true, ""
		}
		if tok == "--allow-for" || strings.HasPrefix(tok, "--allow-for=") {
			return nil, false, "started with --allow-for by an older herdrex without allow_until"
		}
		if len(exactArgs) == 0 {
			for _, unrecorded := range []string{"--allow", "--ssh-option", "--multi-host", "--notify", "--add-host"} {
				if tok == unrecorded || strings.HasPrefix(tok, unrecorded+"=") {
					return nil, false, "started by an older herdrex with flags not stored in its record"
				}
			}
		}
	}
	if len(exactArgs) > 0 {
		args = normalizeLANArgs(slices.Clone(exactArgs))
		if !hasLongFlag(args, "daemon") {
			args = append(args, "--daemon")
		}
		if r.Log != "" && !hasLongFlag(args, "log") {
			args = append(args, "--log", r.Log)
		}
		if !hasLongFlag(args, "port") && !hasLongFlag(args, "listen") && len(r.URLs) > 0 {
			if ap, ok := urlAddr(r.URLs[0]); ok && ap.Port() > 0 {
				args = append(args, "--port", strconv.Itoa(int(ap.Port())))
			}
		}
		return args, false, ""
	}
	return restartArgs(r), false, ""
}

// restartDaemons stops and restarts persistent background (--daemon) bridges
// registered in regDir on newBin. Foreground bridges and --new/--start bridges
// that own a backend server are left running untouched.
func restartDaemons(ctx context.Context, regDir, newBin string, dryRun bool, out io.Writer) error {
	return restartBridges(ctx, regDir, newBin, nil, 25*time.Second, dryRun, true, false, out)
}

func restartOneBridge(ctx context.Context, regDir, newBin string, r registry.Record, args []string, wait time.Duration, dryRun bool, out io.Writer) error {
	if dryRun {
		fmt.Fprintf(out, "$ %s stop %d\n", shellWord(newBin), r.PID)
		fmt.Fprintf(out, "$ %s %s\n", shellWord(newBin), shellWords(args))
		return nil
	}
	if err := stopDaemonBridge(regDir, r.PID, wait); err != nil {
		fmt.Fprintf(out, "failed to stop daemon pid %d (%s): %v\n", r.PID, firstBridgeLabel(r), err)
		return err
	}
	startOut, err := startDaemonBridge(ctx, newBin, args)
	if err != nil {
		fmt.Fprintf(out, "daemon pid %d (%s) was stopped, and starting the new bridge failed: %v\n", r.PID, firstBridgeLabel(r), err)
		if trimmed := strings.TrimSpace(startOut); trimmed != "" {
			fmt.Fprintln(out, trimmed)
		}
		fmt.Fprintf(out, "start it manually with: %s %s\n", shellWord(newBin), shellWords(args))
		return err
	}
	if newPID := parseDaemonPID(startOut); newPID > 0 {
		fmt.Fprintf(out, "restarted daemon pid %d -> pid %d (%s)\n", r.PID, newPID, firstBridgeLabel(r))
	} else {
		fmt.Fprintf(out, "restarted daemon pid %d (%s)\n", r.PID, firstBridgeLabel(r))
	}
	return nil
}

func restartBridges(ctx context.Context, regDir, newBin string, pids []int, wait time.Duration, dryRun, quietEmpty, outdated bool, out io.Writer) error {
	records := slices.Collect(registry.All(regDir))
	prepareArgs := func(r registry.Record) (args []string, ownsServer bool, skipReason string) {
		if r.Temporary || r.OwnsServer {
			return nil, true, ""
		}
		if len(r.Args) == 0 {
			return inspectLegacyDaemon(r)
		}
		return restartArgs(r), false, ""
	}
	if len(pids) > 0 {
		byPID := make(map[int]registry.Record, len(records))
		for _, r := range records {
			byPID[r.PID] = r
		}
		seen := make(map[int]bool, len(pids))
		var failed error
		for _, pid := range pids {
			if seen[pid] {
				continue
			}
			seen[pid] = true
			r, ok := byPID[pid]
			if !ok {
				fmt.Fprintf(out, "herdrex restart: no herdrex bridge runs as pid %d\n", pid)
				failed = fmt.Errorf("not every daemon bridge restarted")
				continue
			}
			if !r.Daemon {
				fmt.Fprintf(out, "herdrex restart: pid %d (%s) runs in the foreground; stop it with Ctrl+C and start it again\n", r.PID, firstBridgeLabel(r))
				failed = fmt.Errorf("not every daemon bridge restarted")
				continue
			}
			args, ownsServer, skipReason := prepareArgs(r)
			if ownsServer {
				fmt.Fprintf(out, "herdrex restart: pid %d (%s) owns a --new/--start server; restarting it would stop its server\n", r.PID, firstBridgeLabel(r))
				failed = fmt.Errorf("not every daemon bridge restarted")
				continue
			}
			if skipReason != "" {
				fmt.Fprintf(out, "herdrex restart: pid %d (%s): %s; stop and start it manually\n", r.PID, firstBridgeLabel(r), skipReason)
				failed = fmt.Errorf("not every daemon bridge restarted")
				continue
			}
			if err := restartOneBridge(ctx, regDir, newBin, r, args, wait, dryRun, out); err != nil {
				failed = fmt.Errorf("not every daemon bridge restarted")
			}
		}
		return failed
	}
	if len(records) == 0 {
		if !quietEmpty && !dryRun {
			fmt.Fprintln(out, "no herdrex bridge is running")
		}
		return nil
	}
	targetVer := normalizeVersion(buildVersion())
	targetBin := canonicalBinPath(newBin)
	var foreground []string
	var failed error
	for _, r := range records {
		if !r.Daemon {
			foreground = append(foreground, strconv.Itoa(r.PID))
			continue
		}
		if outdated {
			if r.Exe != "" && targetBin != "" && canonicalBinPath(r.Exe) != targetBin {
				if !dryRun {
					fmt.Fprintf(out, "leaving daemon pid %d (%s) running: started from %s\n", r.PID, firstBridgeLabel(r), r.Exe)
				}
				continue
			}
			if targetVer != "" && targetVer != "(devel)" && normalizeVersion(r.Version) == targetVer {
				continue
			}
		}
		args, ownsServer, skipReason := prepareArgs(r)
		if ownsServer {
			fmt.Fprintf(out, "leaving daemon pid %d (%s) running: restarting a --new/--start bridge would stop its server\n", r.PID, firstBridgeLabel(r))
			continue
		}
		if skipReason != "" {
			fmt.Fprintf(out, "leaving daemon pid %d (%s) running: %s; stop and start it manually\n", r.PID, firstBridgeLabel(r), skipReason)
			continue
		}
		if err := restartOneBridge(ctx, regDir, newBin, r, args, wait, dryRun, out); err != nil {
			failed = fmt.Errorf("not every daemon bridge restarted")
		}
	}
	if !dryRun && len(foreground) > 0 {
		fmt.Fprintf(out, "foreground bridge pid %s left running; press Ctrl+C and start again to use the new version\n", strings.Join(foreground, ", "))
	}
	return failed
}

// update runs the update steps of channel, or with dryRun only prints them.
// Every command must exist before the first one runs, so that a missing go
// does not leave brew half-updated.
func update(ctx context.Context, channel, installDir string, dryRun bool, out io.Writer) error {
	steps, needs, ok := updateSteps(channel, installDir)
	if !ok {
		return fmt.Errorf("unknown channel %q: want %s, %s or %s", channel, channelBrew, channelGo, channelScript)
	}
	for _, name := range needs {
		if _, err := lookPath(name); err != nil && !dryRun {
			return fmt.Errorf("update through %s needs %s on PATH: %w", channel, name, err)
		}
	}
	for _, argv := range steps {
		fmt.Fprintf(out, "$ %s\n", strings.Join(argv, " "))
		if dryRun {
			continue
		}
		if err := runStep(ctx, argv, out); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
		}
	}
	if !dryRun {
		fmt.Fprintln(out, "updated")
	}
	return nil
}

func updateCommand() *cobra.Command {
	var channel string
	var dryRun bool
	var restart bool
	cmd := &cobra.Command{
		Use:     "update",
		Aliases: []string{"upgrade"},
		Short:   "Update herdrex to the latest release, through the way it was installed",
		Long: `update finds out how this herdrex was installed and runs that channel's own update:

  brew   brew update, then brew upgrade ` + brewFormula + `
  go     go install ` + goPackage + `
  script run install.sh from the latest release tag, which installs that release into the directory of this binary

The channel is read from where the binary is: a Homebrew Cellar link means brew, the path install.sh recorded means script, $GOBIN or $GOPATH/bin means go. For a binary anywhere else, such as one built from source, give --channel.

After updating, running background (--daemon) bridges are automatically restarted on the new binary (pass --restart=false to leave them running). Foreground bridges and --new/--start bridges that own a backend server are left untouched.`,
		Example: "  herdrex update\n  herdrex upgrade --dry-run\n  herdrex update --channel go\n  herdrex update --restart=false",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if channel == "" {
				var err error
				if channel, err = installedChannel(); err != nil {
					return err
				}
				if channel == "" {
					return fmt.Errorf("cannot tell how this herdrex was installed; give --channel %s, %s or %s", channelBrew, channelGo, channelScript)
				}
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "herdrex %s, updating through %s\n", buildVersion(), channel)
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			installDir := filepath.Dir(exe)
			if err := update(cmd.Context(), channel, installDir, dryRun, out); err != nil {
				return err
			}
			if !restart {
				if !dryRun {
					fmt.Fprintln(out, "skipped restarting running daemon bridges (--restart=false)")
				}
				return nil
			}
			regDir, err := registry.Dir()
			if err != nil {
				return err
			}
			newBin := updatedBinary(channel, exe, installDir)
			if err := postUpdateRestart(cmd.Context(), regDir, newBin, dryRun, out); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: herdrex was updated, but restarting some daemon bridges failed (%v); run 'herdrex restart' to retry\n", err)
			}
			return nil
		},
		SilenceUsage: true,
	}
	cmd.Flags().StringVar(&channel, "channel", "", "update through brew, go or script instead of detecting it from the binary's location")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the commands without running them")
	cmd.Flags().BoolVar(&restart, "restart", true, "restart running background (--daemon) bridges after updating")
	return cmd
}
