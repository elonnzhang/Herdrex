package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
	rexproto "github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

// activeBridges lists the running herdrex bridges on this machine.
// Overridden in tests so unit tests can inject fake registry entries without
// spawning a process named "herdrex".
var activeBridges = defaultActiveBridges

func defaultActiveBridges() ([]registry.Record, error) {
	dir, err := registry.Dir()
	if err != nil {
		return nil, err
	}
	return slices.Collect(registry.All(dir)), nil
}

// resolveHCBridge selects the running herdrex hc bridge to talk to.
// When no hc bridge runs, it fails and prompts the user to start `herdrex hc`.
func resolveHCBridge(pid int) (registry.Record, error) {
	if pid < 0 {
		return registry.Record{}, fmt.Errorf("invalid --pid %d: must be a positive process ID", pid)
	}
	all, err := activeBridges()
	if err != nil {
		return registry.Record{}, err
	}
	var localHC, remoteHC []registry.Record
	for _, r := range all {
		if r.Backend == registry.BackendHC {
			if r.SSHHost != "" {
				remoteHC = append(remoteHC, r)
			} else {
				localHC = append(localHC, r)
			}
		}
	}
	if pid > 0 {
		for _, r := range localHC {
			if r.PID == pid {
				return r, nil
			}
		}
		for _, r := range remoteHC {
			if r.PID == pid {
				return registry.Record{}, fmt.Errorf("bridge pid %d serves remote herdr-core on %s and has no local hc socket", pid, r.SSHHost)
			}
		}
		for _, r := range all {
			if r.PID == pid {
				return registry.Record{}, fmt.Errorf("bridge pid %d is not a herdrex hc bridge", pid)
			}
		}
		return registry.Record{}, fmt.Errorf("no herdrex hc bridge runs as pid %d; start one first with `herdrex hc`", pid)
	}
	if len(localHC) == 0 {
		if len(remoteHC) > 0 {
			return registry.Record{}, fmt.Errorf("bridge pid %d serves remote herdr-core on %s and has no local hc socket; start a local bridge with `herdrex hc`", remoteHC[0].PID, remoteHC[0].SSHHost)
		}
		return registry.Record{}, errors.New("no herdrex hc bridge is running; start one first with `herdrex hc`")
	}
	if len(localHC) > 1 {
		pids := make([]string, len(localHC))
		for i, r := range localHC {
			pids[i] = strconv.Itoa(r.PID)
		}
		return registry.Record{}, fmt.Errorf("multiple herdrex hc bridges are running (pids %s); choose one with --pid", strings.Join(pids, ", "))
	}
	return localHC[0], nil
}

func openHCBridgeClient(pid int) (*hc.Client, registry.Record, error) {
	r, err := resolveHCBridge(pid)
	if err != nil {
		return nil, registry.Record{}, err
	}
	sock := strings.TrimSpace(r.HerdrSocket)
	if sock == "" {
		return nil, registry.Record{}, fmt.Errorf("bridge pid %d has no hc socket recorded", r.PID)
	}
	if sess, ok := strings.CutPrefix(sock, "connect:"); ok {
		return hc.NewClient(hc.CommandDialer("hc", sess)), r, nil
	}
	return hc.NewSocketClient(sock), r, nil
}

func rexHCCommand() *cobra.Command {
	var pid int
	cmd := &cobra.Command{
		Use:   "hc",
		Short: "Inspect and clean up terminals on a running herdrex hc bridge",
		Long: `hc runs quick herdr-core (hc) terminal commands against a running herdrex hc bridge, primarily for the Rex plugin actions.

A herdrex hc bridge must already be running on this machine; otherwise these commands fail and prompt you to start one with ` + "`herdrex hc`" + `.`,
	}
	cmd.PersistentFlags().IntVar(&pid, "pid", 0, "pid of the running herdrex hc bridge (required when several hc bridges run)")

	cmd.AddCommand(
		rexHCLSCommand(&pid),
		rexHCFocusCommand(&pid),
		rexHCRMCommand(&pid),
		rexHCPruneCommand(&pid),
	)
	return cmd
}

func rexHCLSCommand(pid *int) *cobra.Command {
	var all, asJSON bool
	var labelArgs []string
	cmd := &cobra.Command{
		Use:          "ls",
		Short:        "List terminals on a running herdrex hc bridge",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			labels, err := parseHCLabelFilters(labelArgs)
			if err != nil {
				return err
			}
			client, _, err := openHCBridgeClient(*pid)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()

			res, err := client.ListWithParams(ctx, hc.ListParams{All: all, Labels: labels})
			if err != nil {
				return fmt.Errorf("herdrex rex hc ls: %w", err)
			}
			if res.Terminals == nil {
				res.Terminals = []hc.Terminal{}
			}
			for i := range res.Terminals {
				res.Terminals[i].Address = res.Terminals[i].CanonicalAddress()
			}
			if asJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), res)
			}
			return printHCTerminals(cmd.OutOrStdout(), res, all)
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "include finished terminals")
	cmd.Flags().StringArrayVar(&labelArgs, "label", nil, "only terminals carrying K=V (repeatable)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

type hcFocusResult struct {
	Terminal      string `json:"terminal"`
	URL           string `json:"url"`
	HostID        string `json:"host_id"`
	SessionID     string `json:"session_id"`
	WindowID      string `json:"window_id"`
	BlockID       string `json:"block_id"`
	Label         string `json:"label,omitempty"`
	AppConnected  bool   `json:"app_connected"`
	SelectedInApp bool   `json:"selected_in_app"`
}

// orderedLocalBridgeURLs returns urls stably ordered with unix:// and loopback
// http:// URLs first so local commands avoid LAN/Tailscale admission limits.
func orderedLocalBridgeURLs(urls []string) []string {
	var local, other []string
	for _, u := range urls {
		if strings.HasPrefix(u, "unix:") {
			local = append(local, u)
			continue
		}
		if ap, err := netip.ParseAddrPort(strings.TrimPrefix(u, "http://")); err == nil && ap.Addr().Unmap().IsLoopback() {
			local = append(local, u)
			continue
		}
		other = append(other, u)
	}
	return append(local, other...)
}

func rexHCFocusCommand(pid *int) *cobra.Command {
	var asJSON bool
	var clientLabel string
	cmd := &cobra.Command{
		Use:          "focus TERMINAL",
		Short:        "Focus a live hc terminal's tab and pane on the running herdrex hc bridge",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			hcClient, rec, err := openHCBridgeClient(*pid)
			if err != nil {
				return err
			}
			defer hcClient.Close()

			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()

			term, err := hcClient.Get(ctx, args[0])
			if err != nil {
				return fmt.Errorf("herdrex rex hc focus %s: %w", args[0], err)
			}
			addr := cmp.Or(term.CanonicalAddress(), args[0])
			if term.State == "finished" {
				return fmt.Errorf("herdrex rex hc focus %s: terminal has already finished and has no open Rex tab", addr)
			}

			res, err := focusHCTerminalOnBridge(ctx, rec, addr, clientLabel)
			if err != nil {
				return fmt.Errorf("herdrex rex hc focus %s: %w", addr, err)
			}
			if asJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "focused %s (%s %s %s)\n", res.Terminal, res.SessionID, res.WindowID, res.BlockID)
			return err
		},
	}
	cmd.Flags().StringVar(&clientLabel, "client-label", "", "preferred Rex app client label when multiple apps are connected")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

type bridgeAppClient struct {
	ClientID        string `json:"client_id"`
	ConnectionState string `json:"connection_state"`
	Info            struct {
		Label string `json:"label"`
	} `json:"info"`
	Principal struct {
		Kind       string `json:"kind"`
		RemoteAddr string `json:"remote_addr"`
	} `json:"principal"`
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func pickAppClient(clients []bridgeAppClient, clientLabel string) bridgeAppClient {
	isLocal := func(c bridgeAppClient) bool {
		return c.Principal.Kind == "peer" || isLoopbackRemoteAddr(c.Principal.RemoteAddr)
	}
	if clientLabel != "" {
		for _, c := range clients {
			if strings.EqualFold(c.Info.Label, clientLabel) && isLocal(c) {
				return c
			}
		}
		for _, c := range clients {
			if strings.EqualFold(c.Info.Label, clientLabel) {
				return c
			}
		}
	}
	for _, c := range clients {
		if isLocal(c) {
			return c
		}
	}
	return clients[0]
}

func focusHCTerminalOnBridge(ctx context.Context, rec registry.Record, addr, clientLabel string) (hcFocusResult, error) {
	urls := orderedLocalBridgeURLs(rec.URLs)
	if len(urls) == 0 {
		return hcFocusResult{}, fmt.Errorf("bridge pid %d has no listener URLs recorded", rec.PID)
	}
	seenHosts := map[string]bool{}
	var lastErr error
	checkedAnyHost := false
	for _, u := range urls {
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		c, err := rexcli.Dial(dialCtx, u, &rexcli.Options{Kind: "cli", Name: "herdrex"})
		dialCancel()
		if err != nil {
			lastErr = err
			continue
		}
		res, matched, err := tryFocusOnRexListener(ctx, c, rec.PID, u, addr, clientLabel, seenHosts)
		_ = c.Close()
		if matched {
			return res, err
		}
		if err != nil {
			lastErr = err
			continue
		}
		checkedAnyHost = true
	}
	if !checkedAnyHost && lastErr != nil {
		return hcFocusResult{}, fmt.Errorf("cannot query bridge pid %d: %w", rec.PID, lastErr)
	}
	if checkedAnyHost && lastErr != nil {
		return hcFocusResult{}, fmt.Errorf("terminal %s was not found on reachable listeners of bridge pid %d (other listener error: %w)", addr, rec.PID, lastErr)
	}
	return hcFocusResult{}, fmt.Errorf("terminal %s is not exposed in any Rex session on bridge pid %d", addr, rec.PID)
}

func tryFocusOnRexListener(ctx context.Context, c *rexcli.Conn, recPID int, u, addr, clientLabel string, seenHosts map[string]bool) (hcFocusResult, bool, error) {
	var st struct {
		HostID string `json:"host_id"`
	}
	if err := c.Call(ctx, "server.status", nil, &st); err != nil {
		return hcFocusResult{}, false, err
	}
	if st.HostID == "" || seenHosts[st.HostID] {
		return hcFocusResult{}, false, nil
	}
	seenHosts[st.HostID] = true

	hostUUID, err := uuid.Parse(st.HostID)
	if err != nil {
		return hcFocusResult{}, false, fmt.Errorf("invalid host_id %q: %w", st.HostID, err)
	}
	wantBlockID := "block:" + uuid.NewSHA1(hostUUID, []byte("block/"+addr)).String()

	var resolved struct {
		Results []struct {
			Status string `json:"status"`
			Target struct {
				SessionID string `json:"session_id"`
				WindowID  string `json:"window_id"`
				BlockID   string `json:"block_id"`
				Label     string `json:"label"`
			} `json:"target"`
		} `json:"results"`
	}
	if err := c.Call(ctx, "target.resolve", map[string]any{
		"kinds":   []string{"block"},
		"queries": []string{wantBlockID},
	}, &resolved); err != nil {
		return hcFocusResult{}, false, err
	}
	if len(resolved.Results) == 0 || resolved.Results[0].Status != "resolved" {
		return hcFocusResult{}, false, nil
	}
	target := resolved.Results[0].Target
	if err := c.Call(ctx, "session.focus_block", map[string]any{
		"session_id": target.SessionID,
		"block_id":   target.BlockID,
	}, nil); err != nil {
		return hcFocusResult{}, true, err
	}

	var cl struct {
		Clients []bridgeAppClient `json:"clients"`
	}
	if err := c.Call(ctx, "client.list", map[string]any{"kinds": []string{"app"}}, &cl); err != nil {
		return hcFocusResult{}, true, fmt.Errorf("list connected Rex apps: %w", err)
	}
	var connectedApps []bridgeAppClient
	for _, item := range cl.Clients {
		if item.ConnectionState == "" || item.ConnectionState == "connected" {
			connectedApps = append(connectedApps, item)
		}
	}

	selectedInApp := false
	if len(connectedApps) > 0 {
		picked := pickAppClient(connectedApps, clientLabel)
		if err := c.Call(ctx, "client.perform", map[string]any{
			"client_id":  picked.ClientID,
			"action":     "session.select",
			"timeout_ms": 6000,
			"args": map[string]any{
				"session_id": target.SessionID,
				"window_id":  target.WindowID,
			},
		}, nil); err != nil {
			if re, ok := errors.AsType[*rexproto.Error](err); ok {
				switch re.Code {
				case "method_not_found":
					return hcFocusResult{}, true, fmt.Errorf("running herdrex hc bridge (pid %d) is an older build without client.perform; restart that bridge with the updated herdrex binary", recPID)
				case rexproto.CodeRefused:
					return hcFocusResult{}, true, fmt.Errorf("Rex.app refused session.select (%s); enable Remote Control in Rex.app Settings", re.Message)
				}
			}
			return hcFocusResult{}, true, fmt.Errorf("select session in Rex.app: %w", err)
		}
		selectedInApp = true
	}

	return hcFocusResult{
		Terminal:      addr,
		URL:           u,
		HostID:        st.HostID,
		SessionID:     target.SessionID,
		WindowID:      target.WindowID,
		BlockID:       target.BlockID,
		Label:         target.Label,
		AppConnected:  len(connectedApps) > 0,
		SelectedInApp: selectedInApp,
	}, true, nil
}

func rexHCRMCommand(pid *int) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "rm TERMINAL...",
		Short:        "Remove finished terminal(s) on a running herdrex hc bridge",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, _, err := openHCBridgeClient(*pid)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()

			removed := make([]string, 0, len(args))
			var failed error
			for _, target := range args {
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("herdrex rex hc rm: %w", err)
				}
				addr, err := client.Remove(ctx, target)
				if err != nil {
					if len(args) == 1 {
						return fmt.Errorf("herdrex rex hc rm %s: %w", target, err)
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "herdrex rex hc rm %s: %v\n", target, err)
					failed = errors.New("not every terminal was removed")
					continue
				}
				addr = cmp.Or(addr, target)
				removed = append(removed, addr)
				if !asJSON {
					fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", addr)
				}
			}
			if failed != nil {
				return failed
			}
			if asJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]any{"removed": removed})
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func rexHCPruneCommand(pid *int) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "prune",
		Short:        "Remove all finished terminals on a running herdrex hc bridge",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, _, err := openHCBridgeClient(*pid)
			if err != nil {
				return err
			}
			defer client.Close()

			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()

			res, err := client.List(ctx, true)
			if err != nil {
				return fmt.Errorf("herdrex rex hc prune: %w", err)
			}

			removed := []string{}
			var firstErr error
			for _, t := range res.Terminals {
				if t.State != "finished" {
					continue
				}
				target := t.CanonicalAddress()
				if target == "" {
					continue
				}
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("herdrex rex hc prune: %w", err)
				}
				addr, err := client.Remove(ctx, target)
				if err != nil {
					if hc.IsNotFound(err) {
						continue
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "herdrex rex hc prune %s: %v\n", target, err)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				addr = cmp.Or(addr, target)
				removed = append(removed, addr)
				if !asJSON {
					fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", addr)
				}
			}
			if firstErr != nil {
				return errors.New("not every finished terminal was removed")
			}
			if asJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]any{
					"removed": removed,
					"count":   len(removed),
				})
			}
			if len(removed) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "no finished terminals to remove")
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func parseHCLabelFilters(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--label %q: want KEY=VALUE", item)
		}
		out[k] = v
	}
	return out, nil
}

func writeIndentedJSON(w io.Writer, v any) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

func printHCTerminals(w io.Writer, res hc.ListResult, all bool) error {
	if len(res.Terminals) == 0 {
		if !all && res.HiddenFinished > 0 {
			_, err := fmt.Fprintf(w, "no live terminals (%d finished; pass --all to list them)\n", res.HiddenFinished)
			return err
		}
		_, err := fmt.Fprintln(w, "no terminals")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ADDRESS\tNAME\tSTATE\tSTATUS\tCOMMAND\tCWD")
	for _, t := range res.Terminals {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			t.CanonicalAddress(),
			cmp.Or(t.Name, "-"),
			formatHCTerminalState(t),
			cmp.Or(string(t.Status), "-"),
			formatHCTerminalCommand(t),
			cmp.Or(t.CWD, "-"),
		)
	}
	return tw.Flush()
}

func formatHCTerminalState(t hc.Terminal) string {
	state := cmp.Or(t.State, "live")
	if state != "finished" {
		return state
	}
	if t.ExitCode != nil {
		return fmt.Sprintf("finished (%d)", *t.ExitCode)
	}
	if t.Signal != "" {
		return fmt.Sprintf("finished (sig %s)", t.Signal)
	}
	if t.Reason != "" {
		return fmt.Sprintf("finished (%s)", t.Reason)
	}
	return "finished"
}

func formatHCTerminalCommand(t hc.Terminal) string {
	if t.Foreground != nil && t.Foreground.Name != "" {
		return t.Foreground.Name
	}
	if t.Template != "" {
		return t.Template
	}
	if len(t.Argv) > 0 {
		return strings.Join(t.Argv, " ")
	}
	if t.Title != "" {
		return t.Title
	}
	return "-"
}
