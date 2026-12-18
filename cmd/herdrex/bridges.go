package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/internal/registry"
)

// register records this bridge for herdrex ls, herdrex stop and the Rex
// plugin. url is the address to hand out, which goes first.
func register(o options, urls []string, url string) (func(), error) {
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
	logFile := os.Getenv(daemonLogEnv)
	os.Unsetenv(daemonLogEnv) // not for the Herdr server it starts
	return registry.Write(dir, registry.Record{
		PID:         os.Getpid(),
		Version:     buildVersion(),
		StartedAt:   time.Now().UTC().Truncate(time.Second),
		URLs:        all,
		Backend:     o.backend,
		HerdrSocket: o.sock,
		SSHHost:     o.sshHost,
		Temporary:   o.temp,
		Log:         logFile,
	})
}

func lsCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List the herdrex bridges running on this machine",
		Long: `ls lists the herdrex bridges running on this machine for this user: pid, the address Rex reaches it at, and the Herdr it serves.

--json prints them as a JSON array, one object per bridge, with pid, version, started_at, urls (the first is the one to hand out), backend ("" or "herdr" for Herdr, "hc" for herdr-core, "tmux" for tmux), herdr_socket (for herdrex --remote, the local end of the forwarded socket), ssh_host, temporary (--new) and log (--daemon).`,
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
	fmt.Fprintln(tw, "PID\tURL\tHERDR\tSINCE")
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
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", r.PID, url, herdr, r.StartedAt.Local().Format("Jan 2 15:04"))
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
