package tmux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMain(m *testing.M) {
	if realBin := os.Getenv("HRX_TMUX_35A_REAL"); realBin != "" {
		os.Exit(runTmux35aVisShim(realBin, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runTmux35aVisShim proxies a real tmux binary while applying tmux 3.4–3.5a's
// server_client_print(c, /*parse=*/0, evb) utf8_stravisx(..., VIS_OCTAL|VIS_CSTYLE|VIS_NOSLASH)
// escaping to cmdq_print outputs (both CLI and control-mode %begin ... 1 blocks).
func runTmux35aVisShim(realBin string, args []string) int {
	cmd := exec.Command(realBin, args...)
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HRX_TMUX_35A_REAL=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	if slices.Contains(args, "-C") {
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		r := bufio.NewReader(stdout)
		inCmdBlock := false
		for {
			b, rerr := r.ReadBytes('\n')
			if len(b) > 0 {
				s := string(b)
				switch {
				case strings.HasPrefix(s, "%begin ") && (strings.HasSuffix(s, " 1\n") || strings.HasSuffix(s, " 1\r\n")):
					inCmdBlock = true
					_, _ = os.Stdout.Write(b)
				case inCmdBlock && (strings.HasPrefix(s, "%end ") || strings.HasPrefix(s, "%error ")):
					inCmdBlock = false
					_, _ = os.Stdout.Write(b)
				case inCmdBlock:
					body := bytes.TrimSuffix(b, []byte("\n"))
					_, _ = os.Stdout.Write(vis35a(body))
					_, _ = os.Stdout.Write([]byte("\n"))
				default:
					_, _ = os.Stdout.Write(b)
				}
			}
			if rerr != nil {
				break
			}
		}
		if err := cmd.Wait(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			return 1
		}
		return 0
	}

	sub := tmuxSubcommand(args)
	if sub == "show-buffer" || sub == "capture-pane" || slices.Contains(args, "-V") {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			return 1
		}
		return 0
	}

	var stdout bytes.Buffer
	cmd.Stdin = os.Stdin
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	_, _ = os.Stdout.Write(vis35a(stdout.Bytes()))
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

func tmuxSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-S" || a == "-L" || a == "-f" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

// vis35a mirrors tmux 3.4–3.5a's utf8_stravisx(..., VIS_OCTAL|VIS_CSTYLE|VIS_NOSLASH).
func vis35a(src []byte) []byte {
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); {
		c := src[i]
		if c >= 0x80 {
			r, size := utf8.DecodeRune(src[i:])
			if r != utf8.RuneError || size > 1 {
				out = append(out, src[i:i+size]...)
				i += size
				continue
			}
		}
		if (c >= 0x20 && c <= 0x7e) || c == '\t' || c == '\n' {
			out = append(out, c)
			i++
			continue
		}
		switch c {
		case '\a':
			out = append(out, '\\', 'a')
		case '\b':
			out = append(out, '\\', 'b')
		case '\v':
			out = append(out, '\\', 'v')
		case '\f':
			out = append(out, '\\', 'f')
		case '\r':
			out = append(out, '\\', 'r')
		default:
			out = append(out, '\\', '0'+c>>6, '0'+c>>3&7, '0'+c&7)
		}
		i++
	}
	return out
}

func TestParseLayoutJSON(t *testing.T) {
	c, err := ParseLayout(`{"V":2,"L":{"t":"h","w":159,"h":48,"x":0,"y":0,"c":[{"t":"p","w":79,"h":48,"x":0,"y":0,"l":0,"i":0,"I":"%0"},{"t":"p","w":79,"h":48,"x":80,"y":0,"a":true,"i":1,"I":"%2"}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if c.Direction != "horizontal" || c.Before.PaneID != "%0" || c.After.PaneID != "%2" {
		t.Fatalf("layout = %+v", c)
	}
	if c.Ratio < 0.49 || c.Ratio > 0.51 {
		t.Fatalf("ratio = %v", c.Ratio)
	}
}

func TestParseLayoutClassic(t *testing.T) {
	c, err := ParseLayout("f91d,120x40,0,0{60x40,0,0,0,59x40,61,0,1}")
	if err != nil {
		t.Fatal(err)
	}
	if c.Direction != "horizontal" || c.Before.PaneID != "%0" || c.After.PaneID != "%1" {
		t.Fatalf("layout = %+v", c)
	}
	// Three children nest to the right, by the cells they take.
	c, err = ParseLayout("120x30,0,0[120x9,0,0,0,120x10,0,10,1,120x9,0,21,2]")
	if err != nil {
		t.Fatal(err)
	}
	if c.Direction != "vertical" || c.Before.PaneID != "%0" || c.After.Direction != "vertical" ||
		c.After.Before.PaneID != "%1" || c.After.After.PaneID != "%2" {
		t.Fatalf("layout = %+v", c)
	}
	// The after part holds the separator between its own two panes.
	if want := 9.0 / 29.0; c.Ratio < want-0.005 || c.Ratio > want+0.005 {
		t.Fatalf("outer ratio = %v, want %v", c.Ratio, want)
	}
	if want := 10.0 / 19.0; c.After.Ratio < want-0.01 || c.After.Ratio > want+0.01 {
		t.Fatalf("inner ratio = %v, want %v", c.After.Ratio, want)
	}
	// Nested splits.
	c, err = ParseLayout("c3a7,80x24,0,0{40x24,0,0,0,39x24,41,0[39x12,41,0,1,39x11,41,13,2]}")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Leaves(nil); !slices.Equal(got, []string{"%0", "%1", "%2"}) {
		t.Fatalf("leaves = %v", got)
	}
	for _, bad := range []string{"", "x", "80x24,0,0{40x24,0,0,0", "80x24,0,0[1x1,0,0,0]", `{"V":2,"L":{"t":"q"}}`} {
		if _, err := ParseLayout(bad); err == nil {
			t.Errorf("ParseLayout(%q) succeeded", bad)
		}
	}
}

func TestUnescapeOctalAndOutput(t *testing.T) {
	for in, want := range map[string]string{
		`  lead`:                     "  lead",
		`\033[31mred\033[0m\015\012`: "\x1b[31mred\x1b[0m\r\n",
		`back\134slash`:              `back\slash`,
		`中文🚀`:                        "中文🚀",
		`trunc\03`:                   `trunc\03`,
		`\08x`:                       `\08x`,
	} {
		if got := string(UnescapeOctal(in)); got != want {
			t.Errorf("UnescapeOctal(%q) = %q, want %q", in, got, want)
		}
	}
	id, data, ok := ParseOutputNotification(`%output %3  two spaces\015`)
	if !ok || id != "%3" || string(data) != " two spaces\r" {
		t.Fatalf("output = %q %q %v", id, data, ok)
	}
	id, data, ok = ParseOutputNotification(`%extended-output %4 12 : x\033y: z`)
	if !ok || id != "%4" || string(data) != "x\x1by: z" {
		t.Fatalf("extended = %q %q %v", id, data, ok)
	}
	if _, _, ok := ParseOutputNotification("%window-add @1"); ok {
		t.Fatal("window-add parsed as output")
	}
	if got := string(unescapeCapture(`a\\b\033c`)); got != "a\\b\x1bc" {
		t.Fatalf("unescapeCapture = %q", got)
	}
}

func TestSpawnCommand(t *testing.T) {
	for _, tc := range []struct {
		p    SpawnParams
		want []string
	}{
		{SpawnParams{}, nil},
		{SpawnParams{Line: "echo hi"}, []string{"--", "echo hi"}},
		{SpawnParams{Argv: []string{"/bin/my sh"}}, []string{"--", "exec '/bin/my sh'"}},
		{SpawnParams{Argv: []string{"sh", "-c", "echo hi"}}, []string{"--", "sh", "-c", "echo hi"}},
	} {
		if got := spawnCommand(tc.p); !slices.Equal(got, tc.want) {
			t.Errorf("spawnCommand(%+v) = %q, want %q", tc.p, got, tc.want)
		}
	}
}

func TestTargetAndEnv(t *testing.T) {
	t.Setenv("TMUX", "/tmp/outer,123,0")
	if got := ResolveTarget("", ""); got.SocketPath != "/tmp/outer" {
		t.Fatalf("target from $TMUX = %+v", got)
	}
	if got := ResolveTarget("/x/y.sock", "n"); got.SocketPath != "/x/y.sock" || got.SocketName != "" {
		t.Fatalf("explicit path = %+v", got)
	}
	if got := ResolveTarget("", "work"); got.SocketName != "work" {
		t.Fatalf("explicit name = %+v", got)
	}
	t.Setenv("TMUX", "")
	if got := ResolveTarget("", ""); got.SocketName != "default" || got.Label() != "default" {
		t.Fatalf("default target = %+v", got)
	}
	args := Target{SocketPath: "/s"}.BaseArgs()
	if !slices.Equal(args, []string{"-u", "-S", "/s"}) {
		t.Fatalf("base args = %v", args)
	}
	env := CleanEnv([]string{"A=1", "TMUX=/x,1,0", "TMUX_PANE=%1", "TMUXX=2"})
	if !slices.Equal(env, []string{"A=1", "TMUXX=2"}) {
		t.Fatalf("CleanEnv = %v", env)
	}
}

func TestFakeServer(t *testing.T) {
	ctx := context.Background()
	f := NewFakeServer()
	a, err := f.NewSession(ctx, SpawnParams{SessionName: "a", CWD: "/tmp/a", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.NewSession(ctx, SpawnParams{SessionName: "a"}); err == nil {
		t.Fatal("duplicate session name accepted")
	}
	sp, err := f.SplitWindow(ctx, SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 30})
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := f.Snapshot(ctx)
	if len(snap.Sessions) != 1 || len(snap.Windows) != 1 || len(snap.Panes) != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	lay, err := ParseLayout(snap.Windows[0].Layout)
	if err != nil || lay.Before.PaneID != a.PaneID || lay.After.PaneID != sp.PaneID || lay.Ratio < 0.65 || lay.Ratio > 0.75 {
		t.Fatalf("layout %q -> %+v, %v", snap.Windows[0].Layout, lay, err)
	}
	// Break and join.
	win, err := f.BreakPane(ctx, sp.PaneID)
	if err != nil {
		t.Fatal(err)
	}
	if snap, _ = f.Snapshot(ctx); len(snap.Windows) != 2 {
		t.Fatalf("after break: %d windows", len(snap.Windows))
	}
	if err := f.JoinPane(ctx, sp.PaneID, a.PaneID, false, false, 50); err != nil {
		t.Fatal(err)
	}
	if snap, _ = f.Snapshot(ctx); len(snap.Windows) != 1 || snap.Windows[0].ID != a.WindowID {
		t.Fatalf("after join: %+v (broken window %s)", snap.Windows, win)
	}
	// Options and streams.
	if err := f.SetOption(ctx, "pane", a.PaneID, "@rex_label", "x"); err != nil {
		t.Fatal(err)
	}
	if snap, _ = f.Snapshot(ctx); snap.Panes[0].RexLabel != "x" {
		t.Fatalf("option lost: %+v", snap.Panes[0])
	}
	st, err := f.OpenSessionStream(ctx, a.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	var mu sync.Mutex
	_, cancel, err := st.SubscribeAndCapture(ctx, a.PaneID,
		func(b []byte) { mu.Lock(); got.Write(b); mu.Unlock() },
		func(cols, rows int) { mu.Lock(); fmt.Fprintf(&got, "<%dx%d>", cols, rows); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	f.WriteOutput(a.PaneID, []byte("hello"))
	f.ResizeWindow(ctx, a.WindowID, 100, 30)
	f.WriteOutput(a.PaneID, []byte("big"))
	cancel()
	f.WriteOutput(a.PaneID, []byte("ignored"))
	f.ResizeWindow(ctx, a.WindowID, 90, 30)
	mu.Lock()
	if got.String() != "hello<100x15>big" { // a is above the joined pane
		t.Fatalf("stream got %q", got.String())
	}
	mu.Unlock()
	// Killing the last pane of the last window removes the session and ends the stream.
	for _, p := range snap.Panes {
		f.KillPane(ctx, p.ID)
	}
	select {
	case <-st.Done():
	case <-time.After(time.Second):
		t.Fatal("stream outlived its session")
	}
	if snap, _ = f.Snapshot(ctx); len(snap.Sessions) != 0 {
		t.Fatalf("session left: %+v", snap)
	}
}

// TestRealTmux runs against a tmux server of its own, under /tmp, that
// reads no configuration; it never reaches the user's tmux.
func TestRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	missing := NewCLIDriver(Target{SocketPath: filepath.Join(os.TempDir(), "hrx-tmux-missing.sock")})
	if _, err := missing.Ping(ctx); err == nil {
		t.Fatal("Ping found a server where there is none")
	}
	if _, err := os.Stat(missing.Target.SocketPath); err == nil {
		t.Fatal("Ping started a server")
	}

	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	if !strings.HasPrefix(srv.Target.SocketName, "herdrex-test-") {
		t.Fatalf("isolated server target = %+v", srv.Target)
	}
	d := NewCLIDriver(srv.Target)
	info, err := d.Ping(ctx)
	if err != nil || info.Version == "" {
		t.Fatalf("Ping = %+v, %v", info, err)
	}
	if _, err := StartServerAt(ctx, srv.Target); err == nil {
		t.Fatal("StartServerAt took over a running server")
	}
	snap, err := d.Snapshot(ctx)
	if err != nil || len(snap.Sessions) != 0 {
		t.Fatalf("empty server snapshot = %+v, %v", snap, err)
	}

	a, err := d.NewSession(ctx, SpawnParams{SessionName: "one", CWD: "/tmp", Env: map[string]string{"HRX_T": "yes"}, Argv: []string{"sh", "-c", "echo $HRX_T:$PWD; exec sh"}, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetOption(ctx, "pane", a.PaneID, "@rex_label", "my label"); err != nil {
		t.Fatal(err)
	}
	sp, err := d.SplitWindow(ctx, SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 50, Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	snap, err = d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Sessions) != 1 || len(snap.Windows) != 1 || len(snap.Panes) != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	lay, err := ParseLayout(snap.Windows[0].Layout)
	if err != nil || lay.IsLeaf() || lay.Direction != "horizontal" || lay.Before.PaneID != a.PaneID || lay.After.PaneID != sp.PaneID {
		t.Fatalf("layout %q -> %+v, %v", snap.Windows[0].Layout, lay, err)
	}
	for _, p := range snap.Panes {
		if p.ID == a.PaneID && p.RexLabel != "my label" {
			t.Fatalf("pane label = %q", p.RexLabel)
		}
	}

	// A control stream: capture, then live output, typing and resizing.
	st, err := d.OpenSessionStream(ctx, a.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var mu sync.Mutex
	var live bytes.Buffer
	capt, stop, err := st.SubscribeAndCapture(ctx, a.PaneID,
		func(b []byte) { mu.Lock(); live.Write(b); mu.Unlock() },
		func(cols, rows int) { mu.Lock(); fmt.Fprintf(&live, "<size %dx%d>", cols, rows); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if capt.Width == 0 || (capt.Height != 24 && capt.Height != 23) || len(capt.NormalVisible) != capt.Height || capt.SavedCursorX != 0 || capt.SavedCursorY != 0 {
		t.Fatalf("capture = %+v", capt)
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			mu.Lock()
			done := ok()
			mu.Unlock()
			if done {
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("timed out waiting for %s; live = %q", what, live.String())
	}
	if err := st.SendBytes(ctx, a.PaneID, []byte("echo 中文_$((40+2))\r")); err != nil {
		t.Fatal(err)
	}
	waitFor("typed output", func() bool { return strings.Contains(live.String(), "中文_42") })
	if err := st.SendBytes(ctx, a.PaneID, []byte("trap 'echo wi''nched' WINCH; sleep 60 & echo tr''apped; wait; kill %1 2>/dev/null\r")); err != nil {
		t.Fatal(err)
	}
	waitFor("the trap", func() bool { return strings.Contains(live.String(), "trapped") })
	if err := st.ResizeWindow(ctx, a.WindowID, 100, 30); err != nil {
		t.Fatal(err)
	}
	waitFor("resize", func() bool {
		s, err := d.Snapshot(ctx)
		return err == nil && len(s.Windows) == 1 && s.Windows[0].Width == 100 && s.Windows[0].Height == 30
	})
	// The pane's new size comes before what its program writes at it.
	waitFor("output after the resize", func() bool { return strings.Contains(live.String(), "winched") })
	mu.Lock()
	sized, winched := strings.Index(live.String(), "<size "), strings.Index(live.String(), "winched")
	mu.Unlock()
	if sized < 0 || sized > winched {
		t.Fatalf("the size came after the output written at it: %q", live.String())
	}

	// Formatting and clearing.
	if text, err := d.FormatPane(ctx, a.PaneID, false, false, false, 100); err != nil || !strings.Contains(text, "42") {
		t.Fatalf("FormatPane = %q, %v", text, err)
	}
	if err := d.ClearHistory(ctx, a.PaneID); err != nil {
		t.Fatal(err)
	}

	// Moving, breaking and joining.
	b, err := d.NewSession(ctx, SpawnParams{SessionName: "two", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MoveWindow(ctx, b.SessionID, b.WindowID, a.SessionID, "", true); err != nil {
		t.Fatal(err)
	}
	snap, _ = d.Snapshot(ctx)
	if len(snap.Sessions) != 1 || len(snap.Windows) != 2 {
		t.Fatalf("after move: %+v", snap)
	}
	if err := d.MoveWindow(ctx, a.SessionID, b.WindowID, a.SessionID, a.WindowID, false); err != nil {
		t.Fatal(err)
	}
	snap, _ = d.Snapshot(ctx)
	if i := slices.IndexFunc(snap.Windows, func(w Window) bool { return w.ID == b.WindowID }); i < 0 || snap.Windows[i].Index != 0 {
		t.Fatalf("window not moved before: %+v", snap.Windows)
	}
	nw, err := d.BreakPane(ctx, sp.PaneID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.JoinPane(ctx, sp.PaneID, a.PaneID, false, false, 50); err != nil {
		t.Fatal(err)
	}
	snap, _ = d.Snapshot(ctx)
	if i := slices.IndexFunc(snap.Windows, func(w Window) bool { return w.ID == nw }); i >= 0 {
		t.Fatalf("broken window %s survived the join", nw)
	}
	if err := d.SetZoom(ctx, a.WindowID, a.PaneID, true); err != nil {
		t.Fatal(err)
	}
	snap, _ = d.Snapshot(ctx)
	if i := slices.IndexFunc(snap.Windows, func(w Window) bool { return w.ID == a.WindowID }); i < 0 || !snap.Windows[i].Zoomed {
		t.Fatalf("window not zoomed: %+v", snap.Windows)
	}

	// Topology events.
	events := make(chan struct{}, 16)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go d.WatchTopology(wctx, a.SessionID, func() {
		select {
		case events <- struct{}{}:
		default:
		}
	})
	time.Sleep(300 * time.Millisecond)
	if _, err := d.NewWindow(ctx, SpawnParams{SessionID: a.SessionID, Detached: true, Argv: []string{"sh"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no topology event for a new window")
	}

	// A pane that exits goes away, and its stream notices the session end.
	if err := d.KillSession(ctx, a.SessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("control stream outlived its session")
	}
	if err := srv.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Ping(ctx); err == nil {
		t.Fatal("the server outlived Stop")
	}
}

func TestOlder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.8", "3.2", true}, {"3.1c", "3.2", true}, {"3.2", "3.2", false}, {"3.2a", "3.2", false},
		{"3.10", "3.2", false}, {"4.0", "3.2", false}, {"master", "3.2", false},
	} {
		if got := older(c.a, c.b); got != c.want {
			t.Errorf("older(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestRealTmuxCommandsThroughControl(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d, cli := NewCLIDriver(srv.Target), NewCLIDriver(srv.Target)
	a, err := d.NewSession(ctx, SpawnParams{SessionName: "one", Argv: []string{"sh", "-c", "printf 'x  \\n'; exec sh"}, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	wctx, stop := context.WithCancel(ctx)
	watched := make(chan error, 1)
	go func() { watched <- d.WatchTopology(wctx, a.SessionID, func() {}) }()
	defer func() { stop(); <-watched }()
	for d.ctl.Load() == nil {
		time.Sleep(5 * time.Millisecond)
	}

	// Words a command line would split, expand or end at.
	nameAfter := func(d *CLIDriver, name string) string {
		t.Helper()
		if err := d.RenameWindow(ctx, a.WindowID, name); err != nil {
			t.Fatal(err)
		}
		snap, err := cli.Snapshot(ctx)
		if err != nil || len(snap.Windows) != 1 {
			t.Fatalf("snapshot %+v, %v", snap, err)
		}
		return snap.Windows[0].Name
	}
	name := `it's; #{pane_id} $HOME ~ "q" \ {x}`
	if g, w := nameAfter(d, name), nameAfter(cli, name); g != w {
		t.Fatalf("%q names the window %q through control, %q with a tmux process", name, g, w)
	}
	if err := d.SetOption(ctx, "window", a.WindowID, "@hx_test", "two\nlines"); err != nil {
		t.Fatal(err)
	}
	if v, err := cli.WindowOption(ctx, a.WindowID, "@hx_test"); err != nil || !strings.HasPrefix(v, "two") || !strings.HasSuffix(v, "lines") {
		t.Fatalf("option of two lines = %q, %v", v, err)
	}
	if _, err := d.SplitWindow(ctx, SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 30, Argv: []string{"sh"}}); err != nil {
		t.Fatal(err)
	}
	for started := false; !started; time.Sleep(20 * time.Millisecond) { // until no pane is a tmux about to exec
		s, err := cli.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		started = !slices.ContainsFunc(s.Panes, func(p Pane) bool { return p.CurrentCommand == "tmux" })
	}
	// A control client gets the classic layout, a tmux process the JSON of
	// tmux 3.8: the two must give the same tree.
	var tree func(c *LayoutCell) string
	tree = func(c *LayoutCell) string {
		if c.IsLeaf() {
			return fmt.Sprintf("%s:%dx%d", c.PaneID, c.Width, c.Height)
		}
		return fmt.Sprintf("%s(%s %s)", c.Direction, tree(c.Before), tree(c.After))
	}
	snap := func(d *CLIDriver) Snapshot {
		t.Helper()
		s, err := d.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i, w := range s.Windows {
			l, err := ParseLayout(w.Layout)
			if err != nil {
				t.Fatal(err)
			}
			s.Windows[i].Layout = tree(l)
		}
		return s
	}
	if got, want := snap(d), snap(cli); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("snapshot through control:\n%+v\nwith a tmux process:\n%+v", got, want)
	}
	for _, keep := range []bool{false, true} {
		g, err := d.FormatPane(ctx, a.PaneID, true, keep, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if w, _ := cli.FormatPane(ctx, a.PaneID, true, keep, false, 10); g != w || !strings.Contains(g, "x") {
			t.Fatalf("capture through control %q, with a tmux process %q", g, w)
		}
	}
	if err := d.SelectWindow(ctx, a.SessionID, "@999"); !IsNotFound(err) || !strings.HasPrefix(err.Error(), "tmux select-window: ") {
		t.Fatalf("select a missing window: %v", err)
	}
	if err := d.KillSession(ctx, a.SessionID); err != nil {
		t.Fatalf("kill the control client's last session: %v", err)
	}
	if _, err := d.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot once the control client is gone: %v", err)
	}
}

func TestRealTmuxPaste(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := NewCLIDriver(srv.Target)

	var want []byte
	for len(want) < 40<<10 { // more than one buffer
		for c := 1; c < 256; c++ {
			want = append(want, byte(c))
		}
		want = append(want, "中文 $HOME #{pane_id} \"q\" \\ ; {x}\r\n"...)
	}
	out := filepath.Join(t.TempDir(), "got")
	a, err := d.NewSession(ctx, SpawnParams{SessionName: "p", Width: 80, Height: 24, Argv: []string{"sh", "-c",
		fmt.Sprintf("stty raw -echo -iexten; printf ready; head -c %d > %s; exec sleep 60", len(want), out)}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		screen, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0)
		if err == nil && strings.Contains(screen, "ready") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pane did not get ready: %q, %v", screen, err)
		}
	}
	conn, err := d.OpenSessionStream(ctx, a.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := conn.(*sessionStream)

	// A command list that fails part way leaves the next answers in step.
	if _, _, err := st.SubscribeAndCapture(ctx, "%999", func([]byte) {}, func(int, int) {}); !IsNotFound(err) {
		t.Fatalf("capture a missing pane: %v", err)
	}
	if got, err := st.exec(ctx, "display-message -p after"); err != nil || !slices.Equal(got, []string{"after"}) {
		t.Fatalf("the command after a failed list got %q, %v", got, err)
	}

	if err := st.SendBytes(ctx, a.PaneID, want); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for deadline := time.Now().Add(10 * time.Second); len(got) < len(want) && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(out)
	}
	if !bytes.Equal(got, want) {
		i := 0
		for i < min(len(got), len(want)) && got[i] == want[i] {
			i++
		}
		t.Fatalf("pasted %d bytes, want %d; they differ from byte %d: % x", len(got), len(want), i, got[i:min(len(got), i+48)])
	}

	if err := st.SendBytes(ctx, "%999", want[:1000]); !IsNotFound(err) {
		t.Fatalf("paste into a missing pane: %v", err)
	}
	if bufs, err := d.exec(ctx, []string{"list-buffers"}); err != nil || bufs != "" {
		t.Fatalf("buffers left: %q, %v", bufs, err)
	}
}

func TestRecordsFramingWithNewlines(t *testing.T) {
	raw := recordSep + "$1" + fieldSep + "s1" + fieldSep + "line1\nline2\n" +
		recordSep + "$2" + fieldSep + "s2" + fieldSep + "ok\n"
	got := records(raw)
	if len(got) != 2 {
		t.Fatalf("records = %q (len %d), want 2", got, len(got))
	}
	f0 := strings.Split(got[0], fieldSep)
	if len(f0) != 3 || f0[0] != "$1" || f0[2] != "line1\nline2" {
		t.Fatalf("first record fields = %q", f0)
	}
	f1 := strings.Split(got[1], fieldSep)
	if len(f1) != 3 || f1[0] != "$2" || f1[2] != "ok" {
		t.Fatalf("second record fields = %q", f1)
	}
}

func TestParseOutputNotificationMalformedExtended(t *testing.T) {
	if _, _, ok := ParseOutputNotification("%extended-output %1 0 no-colon-here"); ok {
		t.Fatal("malformed extended-output without colon should return ok=false")
	}
	if id, data, ok := ParseOutputNotification("%extended-output %1 0 : hi"); !ok || id != "%1" || string(data) != "hi" {
		t.Fatalf("valid extended-output = (%q, %q, %v)", id, data, ok)
	}
}

func TestShellQuoteEqualsAndViaMultiline(t *testing.T) {
	if got := ShellQuote("=work"); got != "'=work'" {
		t.Fatalf("ShellQuote(=work) = %q, want '=work'", got)
	}
	if got := ShellQuote("ProxyJump=box"); got != "ProxyJump=box" {
		t.Fatalf("ShellQuote(ProxyJump=box) = %q, want unquoted", got)
	}
	tgt := Target{Via: []string{"/bin/sh", "-c"}}
	cmd := tgt.exec(t.Context(), "printf", "%s", "line1\nline2")
	if strings.ContainsAny(cmd.Args[len(cmd.Args)-1], "\r\n") {
		t.Fatalf("Via command contains raw newline: %q", cmd.Args[len(cmd.Args)-1])
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("Via multiline exec failed: %v", err)
	}
	if string(out) != "line1\nline2" {
		t.Fatalf("Via multiline output = %q, want %q", out, "line1\nline2")
	}
}

func TestFakeServerPasteBracketed(t *testing.T) {
	f := NewFakeServer()
	a, err := f.NewSession(t.Context(), SpawnParams{SessionName: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Paste(t.Context(), a.PaneID, []byte("a\x00b\nc")); err != nil {
		t.Fatal(err)
	}
	if got := string(f.Input(a.PaneID)); got != "ab\nc" {
		t.Fatalf("unbracketed paste = %q, want %q", got, "ab\nc")
	}
	f.WriteOutput(a.PaneID, []byte("\x1b[?2004h"))
	if err := f.Paste(t.Context(), a.PaneID, []byte("x\ny")); err != nil {
		t.Fatal(err)
	}
	if got := string(f.Input(a.PaneID)); got != "ab\nc\x1b[200~x\ny\x1b[201~" {
		t.Fatalf("bracketed paste = %q", got)
	}
}

func TestDqQuotesTilde(t *testing.T) {
	if got := dq([]byte("~/a ~b")); got != `"\176/a \176b"` {
		t.Fatalf("dq = %s", got)
	}
}

func TestViaWrapsAnyShellSyntax(t *testing.T) {
	tgt := Target{Via: []string{"/bin/sh", "-c"}}
	cmd := tgt.exec(t.Context(), "printf", "%s|%s", "a b'c", "$HOME")
	line := cmd.Args[len(cmd.Args)-1]
	if !strings.HasPrefix(line, `sh -c 'eval "$(printf %s `) {
		t.Fatalf("an argument with quotes went to the login shell as it is: %q", line)
	}
	out, err := cmd.Output()
	if err != nil || string(out) != "a b'c|$HOME" {
		t.Fatalf("output = %q, %v", out, err)
	}
	if plain := tgt.exec(t.Context(), "tmux", "-L", "x", "has-session"); plain.Args[len(plain.Args)-1] != "tmux -L x has-session" {
		t.Fatalf("plain words were wrapped: %q", plain.Args)
	}
}

func TestSendBytesNeverNotSentAfterAChunk(t *testing.T) {
	calls := 0
	err := sendBytes(t.Context(), "%1", bytes.Repeat([]byte("x"), 3000), func(context.Context, string) error {
		calls++
		if calls == 2 {
			return errNotSent
		}
		return nil
	})
	if err == nil || IsNotSent(err) || !errors.Is(err, errStreamClosed) {
		t.Fatalf("error after the first chunk = %v; want closed, not unsent", err)
	}
	err = sendBytes(t.Context(), "%1", []byte("x"), func(context.Context, string) error { return errNotSent })
	if !IsNotSent(err) {
		t.Fatalf("error of the first chunk = %v; want unsent", err)
	}
}

// A write that blocks on a full pipe must not keep the reader from taking
// answers, nor finish from closing the stream.
func TestSendDoesNotHoldTheLockWhileWriting(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_, pw := io.Pipe() // nobody reads: the write blocks
	s := &sessionStream{cmd: cmd, stdin: pw, done: make(chan struct{}), subs: map[string][]*subscriber{}}
	e := &cmdEntry{ch: make(chan cmdResult, 1)}
	sent := make(chan error, 1)
	go func() { sent <- s.send("display-message", []*cmdEntry{e}) }()
	for {
		s.mu.Lock()
		n := len(s.pending)
		s.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	delivered := make(chan struct{})
	go func() { s.deliver([]string{"ok"}, false); close(delivered) }()
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("the reader waited on a blocked write")
	}
	if r := <-e.ch; len(r.lines) != 1 || r.lines[0] != "ok" {
		t.Fatalf("result = %+v", r)
	}
	finished := make(chan struct{})
	go func() { s.finish(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("finish waited on a blocked write")
	}
	if err := <-sent; !IsNotSent(err) {
		t.Fatalf("send = %v; want unsent", err)
	}
}

func TestFakeMoveWindowEndsTheEmptySession(t *testing.T) {
	ctx := t.Context()
	f := NewFakeServer()
	a, _ := f.NewSession(ctx, SpawnParams{SessionName: "a"})
	b, _ := f.NewSession(ctx, SpawnParams{SessionName: "b"})
	st, err := f.OpenSessionStream(ctx, b.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.MoveWindow(ctx, b.SessionID, b.WindowID, a.SessionID, "", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.Done():
	case <-time.After(time.Second):
		t.Fatal("the stream of the emptied session stayed open")
	}
}

// TestRealTmuxEdgeCases runs against a tmux server of its own.
func TestRealTmuxEdgeCases(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d, cli := NewCLIDriver(srv.Target), NewCLIDriver(srv.Target)

	// Lines a program writes that look like the end of a control answer.
	now := time.Now().Unix()
	var forged strings.Builder
	for n := range 300 {
		fmt.Fprintf(&forged, "%%end %d %d 1\n%%error %d %d 1\n", now, n, now, n)
	}
	a, err := d.NewSession(ctx, SpawnParams{SessionName: "e", Width: 80, Height: 10, Argv: []string{"sh", "-c",
		`printf '%s' "$1"; printf 'ready\n'; exec sleep 60`, "sh", forged.String()}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, _ := cli.FormatPane(ctx, a.PaneID, false, false, false, 0); strings.Contains(s, "ready") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pane did not get ready")
		}
	}
	// The attach of a missing session fails at once, as not found.
	if _, err := d.OpenSessionStream(ctx, "$999"); !IsNotFound(err) {
		t.Fatalf("stream of a missing session: %v", err)
	}
	conn, err := d.OpenSessionStream(ctx, a.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := conn.(*sessionStream)
	capt, stop, err := st.SubscribeAndCapture(ctx, a.PaneID, func([]byte) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var all []string
	for _, r := range append(capt.History, capt.NormalVisible...) {
		all = append(all, string(r))
	}
	text := strings.Join(all, "\n")
	if !strings.Contains(text, fmt.Sprintf("%%end %d 0 1", now)) || !strings.Contains(text, "ready") {
		t.Fatalf("capture lost the pane's text: %q", text)
	}
	if got, err := st.exec(ctx, "display-message -p after"); err != nil || !slices.Equal(got, []string{"after"}) {
		t.Fatalf("the command after the capture got %q, %v", got, err)
	}
	if bufs, err := cli.exec(ctx, []string{"list-buffers"}); err != nil || bufs != "" {
		t.Fatalf("buffers left: %q, %v", bufs, err)
	}

	// Words tmux's command line would read as a flag, a command end or a home.
	for _, name := range []string{"-x", "a;", "~/w"} {
		if err := cli.RenameWindow(ctx, a.WindowID, name); err != nil {
			t.Fatalf("rename to %q: %v", name, err)
		}
		snap, err := cli.Snapshot(ctx)
		if err != nil || len(snap.Windows) != 1 || snap.Windows[0].Name != name {
			t.Fatalf("window named %q: %+v, %v", name, snap.Windows, err)
		}
	}
	if err := cli.RenameSession(ctx, a.SessionID, "-s"); err != nil {
		t.Fatal(err)
	}

	// Separators in free text leave the fields where they are.
	if err := cli.SetOption(ctx, "pane", a.PaneID, "@rex_label", "a"+recordSep+"b"+fieldSep+"c"); err != nil {
		t.Fatal(err)
	}
	snap, err := cli.Snapshot(ctx)
	if err != nil || len(snap.Panes) != 1 {
		t.Fatalf("snapshot %+v, %v", snap, err)
	}
	if p := snap.Panes[0]; p.RexLabel != "a_b_c" || p.FloatParent != "" || p.ID != a.PaneID {
		t.Fatalf("pane = %+v", p)
	}

	// A paste that starts like a flag, with a ~, reaches the program as it is.
	out := filepath.Join(t.TempDir(), "got")
	want := "-n ~/x ~ \"q\";\n"
	b, err := d.NewSession(ctx, SpawnParams{SessionName: "p", Width: 80, Height: 10, Argv: []string{"sh", "-c",
		fmt.Sprintf("stty raw -echo -iexten; printf ready; head -c %d > %s; exec sleep 60", len(want), out)}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, _ := cli.FormatPane(ctx, b.PaneID, false, false, false, 0); strings.Contains(s, "ready") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pane did not get ready")
		}
	}
	pconn, err := d.OpenSessionStream(ctx, b.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer pconn.Close()
	if err := pconn.Paste(ctx, b.PaneID, []byte(want)); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); len(got) < len(want) && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(out)
	}
	if string(got) != want {
		t.Fatalf("pasted %q, want %q", got, want)
	}
}

func TestRealTmux35aVisOutput(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })

	shim := filepath.Join(t.TempDir(), "tmux-35a")
	script := fmt.Sprintf("#!/bin/sh\nHRX_TMUX_35A_REAL=%s exec %s \"$@\"\n", ShellQuote(realTmux), ShellQuote(self))
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt := srv.Target
	tgt.Bin = shim
	d := NewCLIDriver(tgt)

	a, err := d.NewSession(ctx, SpawnParams{SessionName: "s35a", CWD: "/tmp", Argv: []string{"sh", "-c", "printf ready; exec sleep 60"}, Width: 80, Height: 24})
	if err != nil {
		t.Fatalf("NewSession under tmux 3.5a vis escaping: %v", err)
	}
	sp, err := d.SplitWindow(ctx, SpawnParams{TargetPane: a.PaneID, Horizontal: true, Percent: 50, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatalf("SplitWindow under tmux 3.5a vis escaping: %v", err)
	}
	nw, err := d.NewWindow(ctx, SpawnParams{SessionID: a.SessionID, Detached: true, Argv: []string{"sleep", "60"}})
	if err != nil {
		t.Fatalf("NewWindow under tmux 3.5a vis escaping: %v", err)
	}
	// Free text containing literal \036/\037 must survive intact, while embedded
	// separators must still be neutralized without breaking field parsing.
	if err := d.SetOption(ctx, "pane", a.PaneID, "@rex_label", `lit\036\037_`+recordSep+"x"+fieldSep+"y"); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot under tmux 3.5a vis escaping: %v", err)
	}
	if len(snap.Sessions) != 1 || len(snap.Windows) != 2 || len(snap.Panes) != 3 {
		t.Fatalf("snapshot = %+v, want 1 session / 2 windows / 3 panes", snap)
	}
	var gotLabel string
	for _, p := range snap.Panes {
		if p.ID == a.PaneID {
			gotLabel = p.RexLabel
		}
	}
	if wantLabel := `lit\036\037__x_y`; gotLabel != wantLabel {
		t.Fatalf("pane label = %q, want %q", gotLabel, wantLabel)
	}

	// Control-mode SubscribeAndCapture (display-message -p) and WatchTopology commands.
	st, err := d.OpenSessionStream(ctx, a.SessionID)
	if err != nil {
		t.Fatalf("OpenSessionStream under tmux 3.5a vis escaping: %v", err)
	}
	defer st.Close()
	capt, stop, err := st.SubscribeAndCapture(ctx, a.PaneID, func([]byte) {}, nil)
	if err != nil {
		t.Fatalf("SubscribeAndCapture under tmux 3.5a vis escaping: %v", err)
	}
	stop()
	if capt.Width == 0 || (capt.Height != 24 && capt.Height != 23) || capt.SavedCursorX != 0 || capt.SavedCursorY != 0 {
		t.Fatalf("capture = %+v", capt)
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go d.WatchTopology(wctx, a.SessionID, func() {})
	for deadline := time.Now().Add(5 * time.Second); d.ctl.Load() == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("WatchTopology did not attach control client")
		}
	}
	snap2, err := d.Snapshot(ctx)
	if err != nil || len(snap2.Panes) != 3 {
		t.Fatalf("control-mode Snapshot under tmux 3.5a vis escaping: %+v, %v", snap2, err)
	}
	if sp.PaneID == "" || nw.WindowID == "" {
		t.Fatalf("unexpected empty ids: sp=%+v nw=%+v", sp, nw)
	}
}

func TestRealTmuxFormatPaneAlternateScreenOmitsHistory(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := NewCLIDriver(srv.Target)

	gate := filepath.Join(t.TempDir(), "leave")
	script := fmt.Sprintf(
		`i=0; while [ $i -lt 10 ]; do printf 'hist_%%d\n' "$i"; i=$((i+1)); done; `+
			`printf '\033[?1049h\033[HALT_VIEW'; `+
			`while [ ! -f %s ]; do sleep 0.05; done; `+
			`printf '\033[?1049l\nBACK_NORMAL\n'; exec sleep 60`,
		ShellQuote(gate),
	)
	a, err := d.NewSession(ctx, SpawnParams{SessionName: "alt", Width: 40, Height: 5, Argv: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "ALT_VIEW") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pane never entered alternate screen")
		}
	}
	gotAlt, err := d.FormatPane(ctx, a.PaneID, false, false, false, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotAlt, "ALT_VIEW") || strings.Contains(gotAlt, "hist_") {
		t.Fatalf("FormatPane on alternate screen leaked normal history: %q", gotAlt)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "BACK_NORMAL") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pane never returned to normal screen")
		}
	}
	gotNorm, err := d.FormatPane(ctx, a.PaneID, false, false, false, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotNorm, "BACK_NORMAL") || !strings.Contains(gotNorm, "hist_0") {
		t.Fatalf("FormatPane on normal screen lost scrollback history: %q", gotNorm)
	}
}

func TestRealTmuxPaneProcesses(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := NewCLIDriver(srv.Target)
	if panes, err := d.PaneProcesses(ctx); err != nil || len(panes) != 0 {
		t.Fatalf("empty server PaneProcesses = %+v, %v", panes, err)
	}

	a, err := d.NewSession(ctx, SpawnParams{SessionName: "one", CWD: "/tmp", Argv: []string{"sleep", "600"}, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, "set-option", "-g", "remain-on-exit", "on"); err != nil {
		t.Fatal(err)
	}
	dead, err := d.SplitWindow(ctx, SpawnParams{TargetPane: a.PaneID, Argv: []string{"sh", "-c", "exit 3"}})
	if err != nil {
		t.Fatal(err)
	}

	check := func(via string) {
		t.Helper()
		var panes []Pane
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if panes, err = d.PaneProcesses(ctx); err != nil {
				t.Fatalf("PaneProcesses %s: %v", via, err)
			}
			if i := slices.IndexFunc(panes, func(p Pane) bool { return p.ID == dead.PaneID }); i >= 0 && panes[i].Dead {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("PaneProcesses %s never showed %s dead: %+v", via, dead.PaneID, panes)
			}
		}
		snap, err := d.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(panes) != 2 || len(snap.Panes) != 2 {
			t.Fatalf("PaneProcesses %s = %+v, want two panes", via, panes)
		}
		for _, p := range panes {
			s := snap.Panes[slices.IndexFunc(snap.Panes, func(s Pane) bool { return s.ID == p.ID })]
			want := Pane{ID: s.ID, SessionID: a.SessionID, PID: s.PID, CurrentCommand: s.CurrentCommand, CurrentPath: s.CurrentPath, TTY: s.TTY, Dead: p.ID == dead.PaneID}
			if p != want {
				t.Fatalf("PaneProcesses %s pane = %+v, want %+v", via, p, want)
			}
			if p.ID == a.PaneID && (p.PID <= 0 || p.CurrentCommand != "sleep" || !strings.HasPrefix(p.TTY, "/dev/") || !strings.HasSuffix(p.CurrentPath, "/tmp")) {
				t.Fatalf("PaneProcesses %s live pane = %+v, want a pid, sleep, a /dev/ terminal and a /tmp cwd", via, p)
			}
		}
	}
	check("over the command line")

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go d.WatchTopology(wctx, a.SessionID, func() {})
	for deadline := time.Now().Add(5 * time.Second); d.ctl.Load() == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("WatchTopology did not attach control client")
		}
	}
	check("over the control connection")
}

func TestRealTmuxServerOptionSessionOrder(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := NewCLIDriver(srv.Target)

	// Empty server: Ping works and SessionOrder is empty.
	info, err := d.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.SessionOrder != "" {
		t.Fatalf("initial SessionOrder = %q, want empty", info.SessionOrder)
	}

	// Set server option @rex_session_order and verify Ping + Snapshot return it.
	if err := d.SetOption(ctx, "server", "", "@rex_session_order", "$2,$0,$1"); err != nil {
		t.Fatal(err)
	}
	info, err = d.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.SessionOrder != "$2,$0,$1" {
		t.Fatalf("Ping SessionOrder = %q, want %q", info.SessionOrder, "$2,$0,$1")
	}
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snap.SessionOrder, []string{"$2", "$0", "$1"}) {
		t.Fatalf("Snapshot SessionOrder = %v, want [$2 $0 $1]", snap.SessionOrder)
	}

	// Unset server option and verify it clears cleanly.
	if err := d.SetOption(ctx, "server", "", "@rex_session_order", ""); err != nil {
		t.Fatal(err)
	}
	info, err = d.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.SessionOrder != "" {
		t.Fatalf("unset SessionOrder = %q, want empty", info.SessionOrder)
	}
}

func TestRealTmuxFormatPaneUnwrap(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv, err := StartIsolatedServer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := NewCLIDriver(srv.Target)

	longLine := "BEGIN_" + strings.Repeat("Z", 40) + "_FINISH"
	a, err := d.NewSession(ctx, SpawnParams{
		SessionName: "unwrap",
		Width:       20,
		Height:      8,
		Argv:        []string{"sh", "-c", "printf '%s\\n' '" + longLine + "'; exec sleep 60"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if s, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0); err == nil && strings.Contains(s, "_FINISH") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pane never rendered wrapped line")
		}
	}
	wrapped, err := d.FormatPane(ctx, a.PaneID, false, false, false, 100)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wrapped, longLine) {
		t.Fatalf("expected line to be wrapped without -J, got %q", wrapped)
	}
	unwrapped, err := d.FormatPane(ctx, a.PaneID, false, false, true, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unwrapped, longLine) {
		t.Fatalf("FormatPane with unwrap=true (-J) did not join line:\ngot:  %q\nwant: %q", unwrapped, longLine)
	}
}
