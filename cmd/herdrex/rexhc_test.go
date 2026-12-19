package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
	rexproto "github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func setFakeActiveBridges(t *testing.T, records []registry.Record) {
	t.Helper()
	prev := activeBridges
	activeBridges = func() ([]registry.Record, error) {
		return records, nil
	}
	t.Cleanup(func() { activeBridges = prev })
}

func runRexHCArgs(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	cmd := command()
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(normalizeLANArgs(args))
	err = cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestRexHCBridgeResolutionErrors(t *testing.T) {
	// 1. No bridges running -> prompt to start herdrex hc.
	setFakeActiveBridges(t, nil)
	_, _, err := runRexHCArgs(t, "rex", "hc", "ls")
	if err == nil || !strings.Contains(err.Error(), "no herdrex hc bridge is running") || !strings.Contains(err.Error(), "herdrex hc") {
		t.Fatalf("no bridges: err = %v, want missing hc bridge error", err)
	}

	// 2. Only a Herdr bridge running -> still error about hc bridge.
	setFakeActiveBridges(t, []registry.Record{
		{PID: 101, Backend: registry.BackendLegacy, HerdrSocket: "/tmp/herdr.sock"},
	})
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls")
	if err == nil || !strings.Contains(err.Error(), "no herdrex hc bridge is running") {
		t.Fatalf("only herdr bridge: err = %v", err)
	}
	// Passing the Herdr bridge PID explicitly must say it is not an hc bridge.
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--pid", "101")
	if err == nil || !strings.Contains(err.Error(), "not a herdrex hc bridge") {
		t.Fatalf("herdr pid: err = %v", err)
	}
	// Passing an unknown PID must say no hc bridge runs as that pid.
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--pid", "999")
	if err == nil || !strings.Contains(err.Error(), "no herdrex hc bridge runs as pid 999") {
		t.Fatalf("unknown pid: err = %v", err)
	}

	// Passing a negative PID must fail with a clear validation error.
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--pid", "-1")
	if err == nil || !strings.Contains(err.Error(), "invalid --pid -1: must be a positive process ID") {
		t.Fatalf("negative pid: err = %v", err)
	}

	// 3. Multiple hc bridges without --pid -> ask for --pid.
	setFakeActiveBridges(t, []registry.Record{
		{PID: 201, Backend: registry.BackendHC, HerdrSocket: "/tmp/hc1.sock"},
		{PID: 202, Backend: registry.BackendHC, HerdrSocket: "/tmp/hc2.sock"},
	})
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls")
	if err == nil || !strings.Contains(err.Error(), "multiple herdrex hc bridges") || !strings.Contains(err.Error(), "--pid") {
		t.Fatalf("multiple hc bridges: err = %v", err)
	}

	// 4. Remote hc bridge has no local socket: ignored during auto-selection when a local hc bridge runs,
	// and produces a clear error when targeted explicitly or when it is the only hc bridge.
	setFakeActiveBridges(t, []registry.Record{
		{PID: 301, Backend: registry.BackendHC, SSHHost: "dev@box", HerdrSocket: "default"},
	})
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls")
	if err == nil || !strings.Contains(err.Error(), "serves remote herdr-core on dev@box") {
		t.Fatalf("only remote hc bridge: err = %v", err)
	}
	_, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--pid", "301")
	if err == nil || !strings.Contains(err.Error(), "serves remote herdr-core on dev@box") {
		t.Fatalf("explicit remote hc pid: err = %v", err)
	}
	setFakeActiveBridges(t, []registry.Record{
		{PID: 301, Backend: registry.BackendHC, SSHHost: "dev@box", HerdrSocket: "default"},
		{PID: 302, Backend: registry.BackendHC, HerdrSocket: "/tmp/local-hc.sock"},
	})
	r, err := resolveHCBridge(0)
	if err != nil || r.PID != 302 {
		t.Fatalf("resolveHCBridge with 1 remote + 1 local = (%+v, %v), want pid 302", r, err)
	}
}

func TestRexHCLSRMAndPrune(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	t1 := fs.AddTerminal(hc.Terminal{
		Name:   "dev",
		CWD:    "/srv/app",
		Status: hc.Status{State: "working"},
		Argv:   []string{"zsh"},
		Labels: hc.Labels{"env": "dev"},
	})
	t2 := fs.AddTerminal(hc.Terminal{
		Name:   "job-ok",
		CWD:    "/srv/job",
		Argv:   []string{"make", "test"},
		Labels: hc.Labels{"env": "dev"},
	})
	t3 := fs.AddTerminal(hc.Terminal{
		Name:   "job-fail",
		CWD:    "/srv/fail",
		Argv:   []string{"false"},
		Labels: hc.Labels{"env": "prod"},
	})
	fs.ExitTerminal(t2, 0, "")
	fs.ExitTerminal(t3, 1, "")

	setFakeActiveBridges(t, []registry.Record{
		{PID: 4242, Backend: registry.BackendHC, HerdrSocket: fs.Socket()},
	})

	// 1. `herdrex rex hc ls` (human) lists only live terminal.
	out, _, err := runRexHCArgs(t, "rex", "hc", "ls")
	if err != nil {
		t.Fatalf("rex hc ls: %v", err)
	}
	if !strings.Contains(out, t1) || strings.Contains(out, t2) || strings.Contains(out, t3) {
		t.Fatalf("rex hc ls output:\n%s\nwant only %s", out, t1)
	}

	// 2. `herdrex rex hc ls --json` returns live terminal and hidden_finished=2.
	out, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--json")
	if err != nil {
		t.Fatalf("rex hc ls --json: %v", err)
	}
	var lsRes hc.ListResult
	if err := json.Unmarshal([]byte(out), &lsRes); err != nil {
		t.Fatalf("decode ls --json: %v\n%s", err, out)
	}
	if len(lsRes.Terminals) != 1 || lsRes.Terminals[0].Address != t1 || lsRes.HiddenFinished != 2 {
		t.Fatalf("ls --json = %+v, want 1 live (%s) and hidden_finished=2", lsRes, t1)
	}

	// 3. `herdrex rex hc ls --all` and `-all` (normalized) list all 3 terminals.
	for _, flag := range []string{"--all", "-all", "-a"} {
		out, _, err = runRexHCArgs(t, "rex", "hc", "ls", flag, "--json")
		if err != nil {
			t.Fatalf("rex hc ls %s --json: %v", flag, err)
		}
		var allRes hc.ListResult
		if err := json.Unmarshal([]byte(out), &allRes); err != nil {
			t.Fatalf("decode ls %s: %v", flag, err)
		}
		if len(allRes.Terminals) != 3 {
			t.Fatalf("ls %s returned %d terminals, want 3", flag, len(allRes.Terminals))
		}
	}

	// 4. `herdrex rex hc ls --all --label env=dev` filters by label.
	out, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--all", "--label", "env=dev", "--json")
	if err != nil {
		t.Fatalf("rex hc ls --label: %v", err)
	}
	var filtered hc.ListResult
	if err := json.Unmarshal([]byte(out), &filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Terminals) != 2 {
		t.Fatalf("filtered terminals = %d, want 2", len(filtered.Terminals))
	}

	// 5. `herdrex rex hc rm` refuses live terminal.
	if _, _, err := runRexHCArgs(t, "rex", "hc", "rm", t1); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("rm live terminal: err = %v, want running error", err)
	}

	// 6. `herdrex rex hc rm` removes finished terminal t2.
	out, _, err = runRexHCArgs(t, "rex", "hc", "rm", t2, "--json")
	if err != nil {
		t.Fatalf("rex hc rm %s --json: %v", t2, err)
	}
	var rmRes struct {
		Removed []string `json:"removed"`
	}
	if err := json.Unmarshal([]byte(out), &rmRes); err != nil {
		t.Fatalf("decode rm --json: %v\n%s", err, out)
	}
	if len(rmRes.Removed) != 1 || rmRes.Removed[0] != t2 {
		t.Fatalf("rm --json = %+v, want [%s]", rmRes, t2)
	}

	// 7. `herdrex rex hc prune --json` removes remaining finished terminal t3 and keeps t1.
	out, _, err = runRexHCArgs(t, "rex", "hc", "prune", "--json")
	if err != nil {
		t.Fatalf("rex hc prune --json: %v", err)
	}
	var pruneRes struct {
		Removed []string `json:"removed"`
		Count   int      `json:"count"`
	}
	if err := json.Unmarshal([]byte(out), &pruneRes); err != nil {
		t.Fatalf("decode prune --json: %v\n%s", err, out)
	}
	if pruneRes.Count != 1 || len(pruneRes.Removed) != 1 || pruneRes.Removed[0] != t3 {
		t.Fatalf("prune --json = %+v, want count=1 removed=[%s]", pruneRes, t3)
	}

	// 8. Second `herdrex rex hc prune` prints clean message and leaves t1 live.
	out, _, err = runRexHCArgs(t, "rex", "hc", "prune")
	if err != nil {
		t.Fatalf("second prune: %v", err)
	}
	if !strings.Contains(out, "no finished terminals to remove") {
		t.Fatalf("second prune output = %q", out)
	}

	out, _, err = runRexHCArgs(t, "rex", "hc", "ls", "--all", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var finalRes hc.ListResult
	if err := json.Unmarshal([]byte(out), &finalRes); err != nil {
		t.Fatal(err)
	}
	if len(finalRes.Terminals) != 1 || finalRes.Terminals[0].Address != t1 {
		t.Fatalf("final terminals = %+v, want only %s", finalRes.Terminals, t1)
	}
}

func TestRexHCFocus(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)

	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })

	// Two windows in the same session, plus a child pane inside the second window,
	// plus a finished terminal.
	t1 := fs.AddTerminal(hc.Terminal{Name: "win-one", CWD: "/srv/app"})
	t2 := fs.AddTerminal(hc.Terminal{Name: "win-two", CWD: "/srv/app"})
	t2Child := fs.AddTerminal(hc.Terminal{Name: "child-pane", CWD: "/srv/app", Parent: t2})
	tDone := fs.AddTerminal(hc.Terminal{Name: "done-job", CWD: "/srv/app"})
	fs.ExitTerminal(tDone, 0, "")

	sockDir, err := os.MkdirTemp("/tmp", "hrx-rexhc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	bridgeSock := filepath.Join(sockDir, "hc.sock")

	ctx, cancel := context.WithCancel(context.Background())

	o := hcOptions{
		options:  options{socket: bridgeSock, notify: false},
		hcSocket: fs.Socket(),
	}
	done := make(chan error, 1)
	go func() { done <- runHC(ctx, o) }()

	var stopOnce sync.Once
	stopBridge := func() error {
		var runErr error
		stopOnce.Do(func() {
			cancel()
			select {
			case runErr = <-done:
			case <-time.After(5 * time.Second):
				runErr = errors.New("runHC did not stop cleanly")
			}
		})
		return runErr
	}
	t.Cleanup(func() {
		if err := stopBridge(); err != nil {
			t.Errorf("stop runHC: %v", err)
		}
	})

	if !hc.DrainUntil(5*time.Second, func() bool {
		_, err := os.Stat(bridgeSock)
		return err == nil
	}) {
		t.Fatalf("timed out waiting for bridge socket %s", bridgeSock)
	}

	bridgeURL := unixURL(bridgeSock)
	setFakeActiveBridges(t, []registry.Record{
		{
			PID:         4242,
			Backend:     registry.BackendHC,
			URLs:        []string{"http://192.0.2.99:9", bridgeURL},
			HerdrSocket: fs.Socket(),
		},
	})

	// 1. Focus child pane in window 2 before any app client connects.
	out, _, err := runRexHCArgs(t, "rex", "hc", "focus", t2Child, "--json")
	if err != nil {
		t.Fatalf("rex hc focus %s: %v", t2Child, err)
	}
	var f1 hcFocusResult
	if err := json.Unmarshal([]byte(out), &f1); err != nil {
		t.Fatalf("decode focus json: %v\n%s", err, out)
	}
	if f1.Terminal != t2Child || f1.SessionID == "" || f1.WindowID == "" || f1.BlockID == "" || f1.AppConnected {
		t.Fatalf("focus result = %+v, want terminal=%s with ids and app_connected=false", f1, t2Child)
	}

	// Verify bridge session view updated active_window_id and focused_block_id.
	inspectClient, err := rexcli.Dial(ctx, bridgeURL, &rexcli.Options{Kind: "cli", Name: "inspect"})
	if err != nil {
		t.Fatal(err)
	}
	defer inspectClient.Close()

	var view struct {
		ActiveWindowID string `json:"active_window_id"`
		Windows        []struct {
			WindowID       string `json:"window_id"`
			FocusedBlockID string `json:"focused_block_id"`
		} `json:"windows"`
	}
	if err := inspectClient.Call(ctx, "session.view", map[string]any{"session_id": f1.SessionID}, &view); err != nil {
		t.Fatalf("session.view: %v", err)
	}
	if view.ActiveWindowID != f1.WindowID {
		t.Fatalf("active_window_id = %q, want %q", view.ActiveWindowID, f1.WindowID)
	}
	matchedWin := false
	for _, w := range view.Windows {
		if w.WindowID == f1.WindowID {
			matchedWin = true
			if w.FocusedBlockID != f1.BlockID {
				t.Fatalf("focused_block_id = %q, want %q", w.FocusedBlockID, f1.BlockID)
			}
		}
	}
	if !matchedWin {
		t.Fatalf("window %s not found in view %+v", f1.WindowID, view)
	}

	// 2. Connect a simulated Rex app client and verify client.perform(session.select)
	//    is sent directly on the hc bridge connection when focusing window 1.
	appClient, err := rexcli.Dial(ctx, bridgeURL, &rexcli.Options{Kind: "app", Name: "Rex", Label: "TestMac"})
	if err != nil {
		t.Fatal(err)
	}
	defer appClient.Close()

	type performReq struct {
		CallID string            `json:"call_id"`
		Action string            `json:"action"`
		Args   map[string]string `json:"args"`
	}
	gotPerform := make(chan performReq, 1)
	go func() {
		for ev := range appClient.Events() {
			if ev.Type != "client_perform_requested" {
				continue
			}
			var req performReq
			if json.Unmarshal(ev.Payload, &req) == nil && req.CallID != "" {
				gotPerform <- req
				_ = appClient.Call(ctx, "client.reply", map[string]any{
					"call_id": req.CallID,
					"result":  nil,
				}, nil)
				return
			}
		}
	}()

	out, _, err = runRexHCArgs(t, "rex", "hc", "focus", t1, "--client-label", "TestMac", "--json")
	if err != nil {
		t.Fatalf("rex hc focus %s: %v", t1, err)
	}
	var f2 hcFocusResult
	if err := json.Unmarshal([]byte(out), &f2); err != nil {
		t.Fatalf("decode focus2 json: %v\n%s", err, out)
	}
	if !f2.AppConnected || !f2.SelectedInApp || f2.WindowID == f1.WindowID {
		t.Fatalf("focus2 = %+v, want app_connected=true selected_in_app=true and distinct window from %s", f2, f1.WindowID)
	}
	select {
	case req := <-gotPerform:
		if req.Action != "session.select" || req.Args["session_id"] != f2.SessionID || req.Args["window_id"] != f2.WindowID {
			t.Fatalf("client_perform_requested = %+v, want session.select(%s, %s)", req, f2.SessionID, f2.WindowID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("simulated Rex app never received client_perform_requested")
	}

	// 3. Focusing a finished terminal fails cleanly.
	if _, _, err := runRexHCArgs(t, "rex", "hc", "focus", tDone); err == nil || !strings.Contains(err.Error(), "already finished") {
		t.Fatalf("focus finished terminal: err = %v, want already finished error", err)
	}

	if err := stopBridge(); err != nil {
		t.Fatalf("runHC exited with error: %v", err)
	}
}

func TestRewriteRexHCArgs(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "ls -all",
			in:   []string{"rex", "hc", "ls", "-all"},
			want: []string{"rex", "hc", "ls", "--all"},
		},
		{
			name: "ls -all=true and -all=false",
			in:   []string{"rex", "hc", "ls", "-all=true", "-all=false"},
			want: []string{"rex", "hc", "ls", "--all=true", "--all=false"},
		},
		{
			name: "pid before ls",
			in:   []string{"rex", "hc", "--pid", "42", "ls", "-all"},
			want: []string{"rex", "hc", "--pid", "42", "ls", "--all"},
		},
		{
			name: "skip flag values matching -all",
			in:   []string{"rex", "hc", "ls", "--label", "-all", "--pid", "-all=1", "--client-label", "-all", "-all"},
			want: []string{"rex", "hc", "ls", "--label", "-all", "--pid", "-all=1", "--client-label", "-all", "--all"},
		},
		{
			name: "stop at double dash",
			in:   []string{"rex", "hc", "ls", "--", "-all", "-all=true"},
			want: []string{"rex", "hc", "ls", "--", "-all", "-all=true"},
		},
		{
			name: "non-ls subcommands unchanged",
			in:   []string{"rex", "hc", "rm", "-all"},
			want: []string{"rex", "hc", "rm", "-all"},
		},
		{
			name: "focus subcommand unchanged",
			in:   []string{"rex", "hc", "focus", "-all=1"},
			want: []string{"rex", "hc", "focus", "-all=1"},
		},
		{
			name: "ls as flag value does not trigger rewrite",
			in:   []string{"rex", "hc", "--label", "ls", "rm", "-all"},
			want: []string{"rex", "hc", "--label", "ls", "rm", "-all"},
		},
		{
			name: "ls as client-label value does not trigger rewrite",
			in:   []string{"rex", "hc", "--client-label", "ls", "focus", "-all"},
			want: []string{"rex", "hc", "--client-label", "ls", "focus", "-all"},
		},
		{
			name: "ls as pid value does not trigger rewrite",
			in:   []string{"rex", "hc", "--pid", "ls", "rm", "-all"},
			want: []string{"rex", "hc", "--pid", "ls", "rm", "-all"},
		},
		{
			name: "no subcommand unchanged",
			in:   []string{"rex", "hc", "-all"},
			want: []string{"rex", "hc", "-all"},
		},
		{
			name: "ls after double dash unchanged",
			in:   []string{"rex", "hc", "--", "ls", "-all"},
			want: []string{"rex", "hc", "--", "ls", "-all"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(tc.in)
			got := rewriteRexHCArgs(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("rewriteRexHCArgs(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !slices.Equal(tc.in, orig) {
				t.Fatalf("rewriteRexHCArgs mutated input: got %q, orig %q", tc.in, orig)
			}
		})
	}
}

func TestOrderedLocalBridgeURLsAndLoopback(t *testing.T) {
	in := []string{
		"http://192.168.1.10:7388",
		"http://[::1]:7388",
		"http://100.64.0.1:7388",
		"http://[::ffff:127.0.0.1]:7388",
		"unix:///tmp/herdrex-hc.sock",
		"http://127.0.0.1:7388",
	}
	want := []string{
		"http://[::1]:7388",
		"http://[::ffff:127.0.0.1]:7388",
		"unix:///tmp/herdrex-hc.sock",
		"http://127.0.0.1:7388",
		"http://192.168.1.10:7388",
		"http://100.64.0.1:7388",
	}
	if got := orderedLocalBridgeURLs(in); !slices.Equal(got, want) {
		t.Fatalf("orderedLocalBridgeURLs = %q, want %q", got, want)
	}

	for addr, wantLoopback := range map[string]bool{
		"":                         false,
		"127.0.0.1:54321":          true,
		"[::1]:54321":              true,
		"[::ffff:127.0.0.1]:54321": true,
		"::ffff:127.0.0.1":         true,
		"192.168.1.5:54321":        false,
		"not-an-ip":                false,
	} {
		if got := isLoopbackRemoteAddr(addr); got != wantLoopback {
			t.Errorf("isLoopbackRemoteAddr(%q) = %v, want %v", addr, got, wantLoopback)
		}
	}
}

func TestPickAppClientPriority(t *testing.T) {
	makeClient := func(id, label, kind, remoteAddr string) bridgeAppClient {
		var c bridgeAppClient
		c.ClientID = id
		c.Info.Label = label
		c.Principal.Kind = kind
		c.Principal.RemoteAddr = remoteAddr
		return c
	}

	// 1. With label: prefer label-matching local (peer or loopback, including v4-mapped v6) over label-matching remote.
	clients := []bridgeAppClient{
		makeClient("c-remote-match", "WorkMac", "remote", "192.168.1.20:5000"),
		makeClient("c-local-other", "OtherMac", "peer", ""),
		makeClient("c-local-match", "workmac", "remote", "[::ffff:127.0.0.1]:5001"),
	}
	if got := pickAppClient(clients, "WorkMac"); got.ClientID != "c-local-match" {
		t.Fatalf("label + local preference: got %q, want c-local-match", got.ClientID)
	}

	// 2. With label: if only remote client matches label, pick it over differently-labeled local client.
	clients2 := []bridgeAppClient{
		makeClient("c-local-other", "OtherMac", "peer", ""),
		makeClient("c-remote-match", "WorkMac", "remote", "192.168.1.20:5000"),
	}
	if got := pickAppClient(clients2, "WorkMac"); got.ClientID != "c-remote-match" {
		t.Fatalf("label remote over non-matching local: got %q, want c-remote-match", got.ClientID)
	}

	// 3. With label: if nothing matches label, fall back to peer/loopback.
	clients3 := []bridgeAppClient{
		makeClient("c-remote", "A", "remote", "192.168.1.20:5000"),
		makeClient("c-peer", "B", "peer", ""),
	}
	if got := pickAppClient(clients3, "Missing"); got.ClientID != "c-peer" {
		t.Fatalf("label miss fallback to peer: got %q, want c-peer", got.ClientID)
	}

	// 4. Without label: prefer local over remote, else first client.
	if got := pickAppClient(clients3, ""); got.ClientID != "c-peer" {
		t.Fatalf("no label prefers peer: got %q, want c-peer", got.ClientID)
	}
	remoteOnly := []bridgeAppClient{
		makeClient("c-r1", "A", "remote", "192.168.1.20:5000"),
		makeClient("c-r2", "B", "remote", "192.168.1.21:5000"),
	}
	if got := pickAppClient(remoteOnly, ""); got.ClientID != "c-r1" {
		t.Fatalf("remote-only fallback: got %q, want c-r1", got.ClientID)
	}
}

func newMockRexControlServer(t *testing.T, handle func(method string, payload json.RawMessage) (any, *rexproto.Error)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols:       []string{rexproto.ControlProtocol},
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()

		ctx := r.Context()
		if _, _, err := ws.Read(ctx); err != nil {
			return
		}
		welcome, _ := json.Marshal(rexproto.Welcome{
			Type:              "welcome",
			Protocol:          rexproto.ControlProtocol,
			Limits:            rexproto.Limits{MaxMessageBytes: rexproto.MaxMessageBytes},
			Client:            rexproto.WelcomeClient{ID: "client:mock"},
			APIRevision:       rexproto.APIRevision,
			APIServerRevision: rexproto.APIRevision,
			APIMinRevision:    rexproto.APIMinRevision,
		})
		if err := ws.Write(ctx, websocket.MessageText, welcome); err != nil {
			return
		}
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var req rexproto.Request
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			resPayload, rpcErr := handle(req.Method, req.Payload)
			resp := rexproto.Response{
				Type:  "response",
				ID:    req.ID,
				Error: rpcErr,
			}
			if rpcErr == nil && resPayload != nil {
				b, _ := json.Marshal(resPayload)
				resp.Payload = b
			}
			out, _ := json.Marshal(resp)
			if err := ws.Write(ctx, websocket.MessageText, out); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestFocusHCTerminalOnBridgeErrors(t *testing.T) {
	ctx := t.Context()
	host1 := uuid.NewString()
	host2 := uuid.NewString()
	addr := "default/t1"

	// 1. Post-dial RPC error with no host cleanly checked -> "cannot query bridge pid".
	errSrv := newMockRexControlServer(t, func(method string, _ json.RawMessage) (any, *rexproto.Error) {
		if method == "server.status" {
			return nil, rexproto.NewError(rexproto.CodeInternal, "status boom", 500)
		}
		return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "unexpected", 404)
	})
	_, err := focusHCTerminalOnBridge(ctx, registry.Record{PID: 77, URLs: []string{errSrv}}, addr, "")
	if err == nil || !strings.Contains(err.Error(), "cannot query bridge pid 77:") || !strings.Contains(err.Error(), "status boom") {
		t.Fatalf("post-dial RPC error = %v, want cannot query bridge pid 77 with status boom", err)
	}

	// 2. One reachable listener does not have the terminal + another listener errors -> partial error message.
	unresolvedSrv := newMockRexControlServer(t, func(method string, _ json.RawMessage) (any, *rexproto.Error) {
		switch method {
		case "server.status":
			return map[string]any{"host_id": host1}, nil
		case "target.resolve":
			return map[string]any{
				"results": []map[string]any{{"status": "not_found"}},
			}, nil
		default:
			return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "unexpected", 404)
		}
	})
	_, err = focusHCTerminalOnBridge(ctx, registry.Record{PID: 78, URLs: []string{unresolvedSrv, errSrv}}, addr, "")
	if err == nil ||
		!strings.Contains(err.Error(), "was not found on reachable listeners of bridge pid 78") ||
		!strings.Contains(err.Error(), "other listener error:") ||
		!strings.Contains(err.Error(), "status boom") {
		t.Fatalf("mixed listener error = %v", err)
	}

	// 3. Reachable listener only, terminal not exposed -> clean not exposed message.
	_, err = focusHCTerminalOnBridge(ctx, registry.Record{PID: 79, URLs: []string{unresolvedSrv}}, addr, "")
	if err == nil || !strings.Contains(err.Error(), "is not exposed in any Rex session on bridge pid 79") {
		t.Fatalf("not exposed error = %v", err)
	}

	// 4. client.list failure surfaces error instead of silently reporting app_connected=false.
	resolvedBase := func(method string) (any, *rexproto.Error, bool) {
		switch method {
		case "server.status":
			return map[string]any{"host_id": host2}, nil, true
		case "target.resolve":
			return map[string]any{
				"results": []map[string]any{{
					"status": "resolved",
					"target": map[string]any{
						"session_id": "session:1",
						"window_id":  "window:1",
						"block_id":   "block:1",
						"label":      "dev",
					},
				}},
			}, nil, true
		case "session.focus_block":
			return map[string]any{}, nil, true
		default:
			return nil, nil, false
		}
	}
	listErrSrv := newMockRexControlServer(t, func(method string, _ json.RawMessage) (any, *rexproto.Error) {
		if res, rpcErr, ok := resolvedBase(method); ok {
			return res, rpcErr
		}
		if method == "client.list" {
			return nil, rexproto.NewError(rexproto.CodeInternal, "list boom", 500)
		}
		return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "unexpected", 404)
	})
	_, err = focusHCTerminalOnBridge(ctx, registry.Record{PID: 80, URLs: []string{listErrSrv}}, addr, "")
	if err == nil || !strings.Contains(err.Error(), "list connected Rex apps:") || !strings.Contains(err.Error(), "list boom") {
		t.Fatalf("client.list error = %v", err)
	}

	// 5. client.perform method_not_found mapping + timeout_ms=6000 verification.
	var gotTimeoutMS int
	methodNotFoundSrv := newMockRexControlServer(t, func(method string, payload json.RawMessage) (any, *rexproto.Error) {
		if res, rpcErr, ok := resolvedBase(method); ok {
			return res, rpcErr
		}
		switch method {
		case "client.list":
			return map[string]any{
				"clients": []map[string]any{{
					"client_id":        "app:1",
					"connection_state": "connected",
					"info":             map[string]any{"label": "Mac"},
					"principal":        map[string]any{"kind": "peer"},
				}},
			}, nil
		case "client.perform":
			var p struct {
				TimeoutMS int `json:"timeout_ms"`
			}
			_ = json.Unmarshal(payload, &p)
			gotTimeoutMS = p.TimeoutMS
			return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "no such method", 404)
		default:
			return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "unexpected", 404)
		}
	})
	_, err = focusHCTerminalOnBridge(ctx, registry.Record{PID: 81, URLs: []string{methodNotFoundSrv}}, addr, "")
	if err == nil || !strings.Contains(err.Error(), "running herdrex hc bridge (pid 81) is an older build without client.perform") {
		t.Fatalf("method_not_found mapping = %v", err)
	}
	if gotTimeoutMS != 6000 {
		t.Fatalf("client.perform timeout_ms = %d, want 6000", gotTimeoutMS)
	}

	// 6. client.perform refused mapping.
	refusedSrv := newMockRexControlServer(t, func(method string, _ json.RawMessage) (any, *rexproto.Error) {
		if res, rpcErr, ok := resolvedBase(method); ok {
			return res, rpcErr
		}
		switch method {
		case "client.list":
			return map[string]any{
				"clients": []map[string]any{{
					"client_id":        "app:1",
					"connection_state": "connected",
					"info":             map[string]any{"label": "Mac"},
					"principal":        map[string]any{"kind": "peer"},
				}},
			}, nil
		case "client.perform":
			return nil, rexproto.NewError(rexproto.CodeRefused, "remote control disabled", 403)
		default:
			return nil, rexproto.NewError(rexproto.CodeMethodNotFound, "unexpected", 404)
		}
	})
	_, err = focusHCTerminalOnBridge(ctx, registry.Record{PID: 82, URLs: []string{refusedSrv}}, addr, "")
	if err == nil ||
		!strings.Contains(err.Error(), "Rex.app refused session.select (remote control disabled)") ||
		!strings.Contains(err.Error(), "enable Remote Control in Rex.app Settings") {
		t.Fatalf("refused mapping = %v", err)
	}
}
