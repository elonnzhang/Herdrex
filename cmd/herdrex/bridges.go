package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/internal/registry"
)

// register records this bridge for herdrex ls, herdrex stop and the Rex
// plugin. url is the address to hand out, which goes first.
func register(o options, urls []string, url string, allowUntil time.Time) (func(), error) {
	dir, err := registry.Dir()
	if err != nil {
		return nil, err
	}
	all := []string{url}
	for _, u := range urls {
		if u != url {
			all = append(all, u)
		}
	}
	logFile := absPath(os.Getenv(daemonLogEnv))
	os.Unsetenv(daemonLogEnv) // not for the Herdr server it starts
	isDaemon := o.daemon || logFile != ""
	ownsServer := o.temp || o.start || o.cleanup
	var restartArgs []string
	if isDaemon && !ownsServer {
		restartArgs = daemonRestartArgs(os.Args[1:], o, all, logFile)
	}
	exe, _ := restartBinaryPath()
	return registry.Write(dir, registry.Record{
		PID:         os.Getpid(),
		Version:     buildVersion(),
		Exe:         exe,
		StartedAt:   time.Now().UTC().Truncate(time.Second),
		URLs:        all,
		Backend:     o.backend,
		HerdrSocket: o.sock,
		SSHHost:     o.sshHost,
		Daemon:      isDaemon,
		Temporary:   o.temp,
		OwnsServer:  ownsServer,
		AllowUntil:  allowUntil.UTC(),
		Log:         logFile,
		Args:        restartArgs,
	})
}

func absPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// absLocalFlagValues resolves relative paths passed to --log (always) and to
// local backend socket flags (when local is true) against the current working
// directory so restarts from another cwd target the same files.
func absLocalFlagValues(args []string, local bool) []string {
	out := slices.Clone(args)
	pathFlag := func(name string) bool {
		if name == "--log" {
			return true
		}
		if !local {
			return false
		}
		return name == "--herdr-socket" || name == "--hc-socket" || name == "--tmux-socket" || name == "-S"
	}
	for i := 0; i < len(out); i++ {
		a := out[i]
		if a == "--" {
			break
		}
		if pathFlag(a) {
			if i+1 < len(out) {
				out[i+1] = absPath(out[i+1])
				i++
			}
			continue
		}
		if idx := strings.IndexByte(a, '='); idx > 0 && pathFlag(a[:idx]) {
			out[i] = a[:idx+1] + absPath(a[idx+1:])
			continue
		}
		if local && len(a) > 2 && strings.HasPrefix(a, "-S") && a[2] != '=' {
			out[i] = "-S" + absPath(a[2:])
		}
	}
	return out
}

// daemonRestartArgs returns normalized CLI arguments that restart a running
// background daemon bridge on the same port, log file, and backend target.
func daemonRestartArgs(rawArgs []string, o options, urls []string, logFile string) []string {
	logFile = absPath(logFile)
	args := absLocalFlagValues(normalizeLANArgs(slices.Clone(rawArgs)), o.sshHost == "")
	if !hasLongFlag(args, "daemon") {
		args = append(args, "--daemon")
	}
	if logFile != "" && !hasLongFlag(args, "log") {
		args = append(args, "--log", logFile)
	}
	if o.socket == "" && o.autoPort && !hasLongFlag(args, "port") && !hasLongFlag(args, "listen") && len(urls) > 0 {
		if ap, ok := urlAddr(urls[0]); ok && ap.Port() > 0 {
			args = append(args, "--port", strconv.Itoa(int(ap.Port())))
		}
	}
	if o.sshHost == "" && !o.temp && !o.start {
		switch o.backend {
		case registry.BackendLegacy, registry.BackendHerdr:
			if o.sock != "" && !hasLongFlag(args, "herdr-socket") {
				args = append(args, "--herdr-socket", absPath(o.sock))
			}
		case registry.BackendTmux:
			if strings.HasPrefix(o.sock, "/") &&
				!hasLongFlag(args, "tmux-socket") && !hasShortFlag(args, 'S') &&
				!hasLongFlag(args, "tmux-name") && !hasShortFlag(args, 'L') {
				args = append(args, "--tmux-socket", absPath(o.sock))
			}
		case registry.BackendHC:
			if strings.HasPrefix(o.sock, "/") &&
				!hasLongFlag(args, "hc-socket") && !hasLongFlag(args, "hc-session") && !hasLongFlag(args, "connect") {
				args = append(args, "--hc-socket", absPath(o.sock))
			} else if sess, ok := strings.CutPrefix(o.sock, "connect:"); ok && sess != "" && !hasLongFlag(args, "hc-session") {
				args = append(args, "--hc-session", sess)
			}
		}
	}
	return args
}

func hasLongFlag(args []string, name string) bool {
	flag := "--" + name
	prefix := flag + "="
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == flag || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func hasShortFlag(args []string, short byte) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if len(a) >= 2 && a[0] == '-' && a[1] == short {
			return true
		}
	}
	return false
}

func lsCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List the herdrex bridges running on this machine",
		Long: `ls lists the herdrex bridges running on this machine for this user: pid, the address Rex reaches it at, the backend it serves, and whether it runs in the foreground or as a background daemon.

--json prints them as a JSON array, one object per bridge, with pid, version, exe, started_at, urls (the first is the one to hand out), backend ("" or "herdr" for Herdr, "hc" for herdr-core, "tmux" for tmux), herdr_socket (for herdrex --remote, the local end of the forwarded socket), ssh_host, daemon (true for background --daemon, false in the foreground), temporary (--new), owns_server (--new or --start), allow_until (--allow-for), log (--daemon) and args (--daemon).`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := registry.Dir()
			if err != nil {
				return err
			}
			return printBridges(cmd.OutOrStdout(), slices.Collect(registry.All(dir)), asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printBridges(w io.Writer, rs []registry.Record, asJSON bool) error {
	if asJSON {
		if rs == nil {
			rs = []registry.Record{}
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(rs)
	}
	if len(rs) == 0 {
		_, err := fmt.Fprintln(w, "no herdrex bridge is running")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PID\tURL\tBACKEND\tMODE\tSINCE")
	for _, r := range rs {
		herdr := r.HerdrSocket
		if r.Backend == registry.BackendHC {
			herdr = "hc:" + herdr
			if r.Temporary {
				herdr += " (new)"
			}
		} else if r.Backend == registry.BackendTmux {
			herdr = "tmux:" + herdr
			if r.Temporary {
				herdr += " (new)"
			}
		} else if r.SSHHost != "" {
			herdr = r.SSHHost + " (ssh)"
		} else if r.Temporary {
			herdr += " (new)"
		}
		url := ""
		if len(r.URLs) > 0 {
			url = r.URLs[0]
		}
		mode := "foreground"
		if r.Daemon {
			mode = "daemon"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", r.PID, url, herdr, mode, r.StartedAt.Local().Format("Jan 2 15:04"))
	}
	return tw.Flush()
}

func stopCommand() *cobra.Command {
	var all bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:          "stop PID... | --all",
		Short:        "Stop herdrex bridges running on this machine",
		Long:         `stop stops the herdrex bridges with these pids, as herdrex ls lists them, or every one with --all. Each gets SIGTERM, as Ctrl+C would, so it cleans up: a Herdr server it started is stopped and its files removed, and a Rex host it added for herdrex test is removed. Only a pid that herdrex ls lists is signalled.`,
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return fmt.Errorf("give the pids to stop or --all, not both")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := registry.Dir()
			if err != nil {
				return err
			}
			var pids []int
			for _, a := range args {
				pid, err := strconv.Atoi(a)
				if err != nil {
					return fmt.Errorf("%q is not a pid", a)
				}
				pids = append(pids, pid)
			}
			if all {
				for r := range registry.All(dir) {
					pids = append(pids, r.PID)
				}
			}
			var failed error
			for _, pid := range pids {
				if err := registry.Stop(dir, pid, wait); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "herdrex stop:", err)
					failed = fmt.Errorf("not every bridge stopped")
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "stopped %d\n", pid)
			}
			return failed
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "stop every bridge herdrex ls lists")
	cmd.Flags().DurationVar(&wait, "wait", 25*time.Second, "how long to wait for each bridge to exit")
	return cmd
}

func restartCommand() *cobra.Command {
	var all bool
	var outdated bool
	var dryRun bool
	var wait time.Duration
	var quietEmpty bool
	cmd := &cobra.Command{
		Use:   "restart [PID... | --all]",
		Short: "Restart background (--daemon) herdrex bridges on this binary",
		Long: `restart stops and restarts running background (--daemon) herdrex bridges using this binary, preserving their listening address, backend target and log file.

With no arguments or with --all, every persistent background daemon bridge is restarted, while foreground bridges and --new/--start bridges that own a backend server are left running. Give one or more PIDs (as herdrex ls lists them) to restart only those daemon bridges. Useful after upgrading herdrex through Homebrew, go install, install.sh or a local build.`,
		Example:      "  herdrex restart\n  herdrex restart 32489\n  herdrex restart --all --dry-run",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if all && len(args) > 0 {
				return fmt.Errorf("give the pids to restart or --all, not both")
			}
			for _, a := range args {
				if _, err := strconv.Atoi(a); err != nil {
					return fmt.Errorf("%q is not a pid", a)
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := registry.Dir()
			if err != nil {
				return err
			}
			bin, err := restartBinaryPath()
			if err != nil {
				return err
			}
			var pids []int
			for _, a := range args {
				pid, _ := strconv.Atoi(a)
				pids = append(pids, pid)
			}
			return restartBridges(cmd.Context(), dir, bin, pids, wait, dryRun, quietEmpty, outdated, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "restart every persistent background (--daemon) bridge (default when no PID is given)")
	cmd.Flags().BoolVar(&outdated, "outdated", false, "only restart daemon bridges running a different version from this binary (and from the same binary path)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the stop and start commands without running them")
	cmd.Flags().DurationVar(&wait, "wait", 25*time.Second, "how long to wait for each bridge to exit")
	cmd.Flags().BoolVar(&quietEmpty, "quiet-empty", false, "print nothing when no bridge is running")
	_ = cmd.Flags().MarkHidden("quiet-empty")
	return cmd
}
