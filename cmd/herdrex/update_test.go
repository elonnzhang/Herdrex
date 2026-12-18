package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
)

func TestDetectChannel(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		exe, resolved, gobin, gopath, h, script string
		want                                    string
	}{
		{"brew link", "/opt/homebrew/bin/herdrex", "/opt/homebrew/Cellar/herdrex/0.3.0/bin/herdrex", "", "", "/Users/a", "", "brew"},
		{"intel brew", "/usr/local/bin/herdrex", "/usr/local/Cellar/herdrex/0.3.0/bin/herdrex", "", "", "/Users/a", "", "brew"},
		{"default go bin", "/Users/a/go/bin/herdrex", "/Users/a/go/bin/herdrex", "", "", "/Users/a", "", "go"},
		{"GOPATH", "/work/gp/bin/herdrex", "/work/gp/bin/herdrex", "", "/other:/work/gp", "/Users/a", "", "go"},
		{"GOBIN", "/opt/tools/herdrex", "/opt/tools/herdrex", "/opt/tools", "", "/Users/a", "", "go"},
		{"GOBIN set hides the default", "/Users/a/go/bin/herdrex", "/Users/a/go/bin/herdrex", "/opt/tools", "", "/Users/a", "", ""},
		{"built from source", "/Users/a/code/Herdrex/bin/herdrex", "/Users/a/code/Herdrex/bin/herdrex", "", "", "/Users/a", "", ""},
		{"install.sh", "/usr/local/bin/herdrex", "/usr/local/bin/herdrex", "", "", "/Users/a", "/usr/local/bin/herdrex", "script"},
		{"install.sh recorded another path", "/usr/local/bin/herdrex", "/usr/local/bin/herdrex", "", "", "/Users/a", "/home/a/.local/bin/herdrex", ""},
		{"copied", "/usr/local/bin/herdrex", "/usr/local/bin/herdrex", "", "", "/Users/a", "", ""},
	} {
		if got := detectChannel(tc.exe, tc.resolved, tc.gobin, tc.gopath, tc.h, tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// stubUpdate replaces the command runner and lookup, and returns what ran.
func stubUpdate(t *testing.T, missing string, failOn string) *[]string {
	t.Helper()
	oldRun, oldLook, oldPost := runStep, lookPath, postUpdateRestart
	t.Cleanup(func() { runStep, lookPath, postUpdateRestart = oldRun, oldLook, oldPost })
	var ran []string
	runStep = func(_ context.Context, argv []string, _ io.Writer) error {
		line := strings.Join(argv, " ")
		ran = append(ran, line)
		if line == failOn {
			return errors.New("exit status 1")
		}
		return nil
	}
	lookPath = func(name string) (string, error) {
		if name == missing {
			return "", errors.New("not found")
		}
		return "/bin/" + name, nil
	}
	postUpdateRestart = restartDaemons
	return &ran
}

func TestUpdateRunsTheChannelsSteps(t *testing.T) {
	for channel, want := range map[string][]string{
		"brew": {"brew update", "brew upgrade elonnzhang/tap/herdrex"},
		"go":   {"go install github.com/elonnzhang/herdrex/cmd/herdrex@latest"},
	} {
		ran := stubUpdate(t, "", "")
		if err := update(t.Context(), channel, "/opt/x", false, &bytes.Buffer{}); err != nil {
			t.Fatalf("%s: %v", channel, err)
		}
		if strings.Join(*ran, ";") != strings.Join(want, ";") {
			t.Errorf("%s ran %v, want %v", channel, *ran, want)
		}
	}
}

func TestUpdateDryRunRunsNothing(t *testing.T) {
	ran := stubUpdate(t, "brew", "") // even brew missing is only printed
	var out bytes.Buffer
	if err := update(t.Context(), "brew", "", true, &out); err != nil {
		t.Fatal(err)
	}
	if len(*ran) != 0 || !strings.Contains(out.String(), "$ brew upgrade elonnzhang/tap/herdrex") {
		t.Errorf("ran %v, printed %q", *ran, out.String())
	}
}

func TestUpdateFailures(t *testing.T) {
	ran := stubUpdate(t, "go", "")
	if err := update(t.Context(), "go", "", false, &bytes.Buffer{}); err == nil || len(*ran) != 0 {
		t.Errorf("missing go: error %v, ran %v", err, *ran)
	}
	ran = stubUpdate(t, "", "brew update")
	if err := update(t.Context(), "brew", "", false, &bytes.Buffer{}); err == nil || len(*ran) != 1 {
		t.Errorf("failing brew update: error %v, ran %v; want it to stop after the first step", err, *ran)
	}
	if err := update(t.Context(), "apt", "", false, &bytes.Buffer{}); err == nil {
		t.Error("unknown channel accepted")
	}
}

func TestUpdateCommandNeedsAChannelForUnknownInstall(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ran := stubUpdate(t, "", "")
	cmd := command()
	cmd.SetArgs([]string{"upgrade", "--channel", "go", "--dry-run"})
	cmd.SetOut(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil || len(*ran) != 0 {
		t.Errorf("upgrade alias: error %v, ran %v", err, *ran)
	}
}

// fakeCurl answers the latest-release lookup with a redirect to tag v9.8.7 and
// any other download with a stand-in install.sh that prints its environment.
// Each call's arguments are appended to $CURL_LOG.
const fakeCurl = `#!/bin/sh
printf '%s\n' "$*" >> "$CURL_LOG"
case "$*" in
*url_effective*) printf 'https://github.com/elonnzhang/Herdrex/releases/tag/v9.8.7' ;;
*) echo 'echo "install.sh HERDREX_VERSION=$HERDREX_VERSION HERDREX_INSTALL_DIR=$HERDREX_INSTALL_DIR"' ;;
esac
`

func TestUpdateScriptRunsInstallShOfTheRelease(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fakeCurl), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "curl.log")
	t.Setenv("CURL_LOG", log)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	var out bytes.Buffer
	if err := update(t.Context(), channelScript, "/opt/x", false, &out); err != nil {
		t.Fatalf("update: %v\n%s", err, out.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "https://raw.githubusercontent.com/elonnzhang/Herdrex/v9.8.7/install.sh") {
		t.Errorf("curl calls:\n%s\nwant install.sh fetched from tag v9.8.7", calls)
	}
	if strings.Contains(string(calls), "/main/") {
		t.Errorf("curl calls:\n%s\nwant nothing fetched from main", calls)
	}
	if !strings.Contains(out.String(), "install.sh HERDREX_VERSION=v9.8.7 HERDREX_INSTALL_DIR=/opt/x") {
		t.Errorf("output:\n%s\nwant install.sh run for v9.8.7 into /opt/x", out.String())
	}
}

func TestResolveUpdatedBinary(t *testing.T) {
	existing := map[string]bool{
		"/opt/homebrew/bin/herdrex":       true,
		"/usr/local/bin/herdrex":          true,
		"/opt/tools/herdrex":              true,
		"/Users/a/go/bin/herdrex":         true,
		"/work/gp/bin/herdrex":            true,
		"/home/a/.local/bin/herdrex":      true,
	}
	exists := func(p string) bool { return existing[p] }
	look := func(string) (string, error) { return "/usr/local/bin/herdrex", nil }

	for _, tc := range []struct {
		name                             string
		channel, exe, installDir         string
		gobin, gopath, home              string
		want                             string
	}{
		{
			name:    "brew cellar path resolves to prefix bin",
			channel: channelBrew,
			exe:     "/opt/homebrew/Cellar/herdrex/0.2.1/bin/herdrex",
			want:    "/opt/homebrew/bin/herdrex",
		},
		{
			name:    "brew symlink stays symlink",
			channel: channelBrew,
			exe:     "/opt/homebrew/bin/herdrex",
			want:    "/opt/homebrew/bin/herdrex",
		},
		{
			name:       "script uses installDir",
			channel:    channelScript,
			exe:        "/tmp/old/herdrex",
			installDir: "/home/a/.local/bin",
			want:       "/home/a/.local/bin/herdrex",
		},
		{
			name:    "go uses GOBIN",
			channel: channelGo,
			exe:     "/Users/a/code/herdrex",
			gobin:   "/opt/tools",
			home:    "/Users/a",
			want:    "/opt/tools/herdrex",
		},
		{
			name:    "go uses GOPATH/bin",
			channel: channelGo,
			exe:     "/Users/a/code/herdrex",
			gopath:  "/work/gp",
			home:    "/Users/a",
			want:    "/work/gp/bin/herdrex",
		},
		{
			name:    "go uses default ~/go/bin",
			channel: channelGo,
			exe:     "/Users/a/code/herdrex",
			home:    "/Users/a",
			want:    "/Users/a/go/bin/herdrex",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveUpdatedBinary(tc.channel, tc.exe, tc.installDir, tc.gobin, tc.gopath, tc.home, exists, look)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRestartArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  registry.Record
		want []string
	}{
		{
			name: "recorded args used verbatim",
			rec:  registry.Record{Daemon: true, Args: []string{"hc", "--hc-session", "dev", "--port", "7389", "--daemon", "--log", "/tmp/hc.log"}},
			want: []string{"hc", "--hc-session", "dev", "--port", "7389", "--daemon", "--log", "/tmp/hc.log"},
		},
		{
			name: "legacy local herdr",
			rec:  registry.Record{Daemon: true, Backend: registry.BackendHerdr, HerdrSocket: "/tmp/herdr.sock", URLs: []string{"http://127.0.0.1:7395"}, Log: "/tmp/h.log"},
			want: []string{"--herdr-socket", "/tmp/herdr.sock", "--port", "7395", "--daemon", "--log", "/tmp/h.log"},
		},
		{
			name: "legacy local hc connect with session",
			rec:  registry.Record{Daemon: true, Backend: registry.BackendHC, HerdrSocket: "connect:dev", URLs: []string{"http://127.0.0.1:7389"}, Log: "/tmp/hc.log"},
			want: []string{"hc", "--connect", "--hc-session", "dev", "--port", "7389", "--daemon", "--log", "/tmp/hc.log"},
		},
		{
			name: "legacy local tmux socket",
			rec:  registry.Record{Daemon: true, Backend: registry.BackendTmux, HerdrSocket: "/tmp/tmux-501/default", URLs: []string{"http://127.0.0.1:7390"}, Log: "/tmp/t.log"},
			want: []string{"tmux", "--tmux-socket", "/tmp/tmux-501/default", "--port", "7390", "--daemon", "--log", "/tmp/t.log"},
		},
		{
			name: "legacy unix listener",
			rec:  registry.Record{Daemon: true, Backend: registry.BackendHerdr, HerdrSocket: "/tmp/h.sock", URLs: []string{"unix:///tmp/rex.sock"}, Log: "/tmp/u.log"},
			want: []string{"--herdr-socket", "/tmp/h.sock", "--listen", "unix:///tmp/rex.sock", "--daemon", "--log", "/tmp/u.log"},
		},
		{
			name: "legacy remote ssh herdr does not pass --ip",
			rec:  registry.Record{Daemon: true, Backend: registry.BackendHerdr, SSHHost: "dev@box", HerdrSocket: "/tmp/fwd.sock", URLs: []string{"http://127.0.0.1:17388", "http://100.64.0.9:17388"}, Log: "/tmp/ssh.log"},
			want: []string{"--remote", "ssh://dev@box", "--ts", "--port", "17388", "--daemon", "--log", "/tmp/ssh.log"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := restartArgs(tc.rec)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRestartDaemonsSkipsForegroundAndOwned(t *testing.T) {
	// Write a real herdrex binary? No: stub stopDaemonBridge and startDaemonBridge,
	// and use a helper process or verify with a real herdrex subprocess test below.
	// Here we verify the updateCommand --restart=false and dry-run behavior with
	// an isolated registry dir.
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	regDir, err := registry.Dir()
	if err != nil {
		t.Fatal(err)
	}
	// Spawn one short-lived sleep process? registry.All checks comm=="herdrex",
	// so TestRestartDaemonsRealSubprocess below exercises real registry.All +
	// real herdrex daemons, foreground bridges, and --new bridges end-to-end.
	var out bytes.Buffer
	if err := restartDaemons(t.Context(), regDir, "/opt/homebrew/bin/herdrex", false, &out); err != nil {
		t.Fatalf("empty regDir: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty output for empty regDir, got %q", out.String())
	}
}

func TestRestartDaemonsRealSubprocess(t *testing.T) {
	// Short /tmp dir so macOS Unix sockets stay well under 104 bytes.
	base, err := os.MkdirTemp("/tmp", "hxu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })

	hcDir := filepath.Join(base, "hc")
	if err := os.MkdirAll(hcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fs, err := hc.NewFakeServer(hcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	stateDir := filepath.Join(base, "state")
	cacheDir := filepath.Join(base, "cache")
	binV1 := filepath.Join(base, "v1", "herdrex")
	binV2 := filepath.Join(base, "v2", "herdrex")
	for _, d := range []string{stateDir, cacheDir, filepath.Dir(binV1), filepath.Dir(binV2)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []struct {
		path string
		ver  string
	}{
		{binV1, "v1.0.0"},
		{binV2, "v2.0.0"},
	} {
		build := exec.CommandContext(t.Context(), "go", "build", "-ldflags", "-X main.version="+b.ver, "-o", b.path, ".")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", b.ver, err, out)
		}
	}

	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	regDir, err := registry.Dir()
	if err != nil {
		t.Fatal(err)
	}

	// Ensure every bridge started in this isolated state dir is stopped on cleanup.
	t.Cleanup(func() {
		c := exec.Command(binV2, "stop", "--all", "--wait", "10s")
		_ = c.Run()
	})

	// Pick two free ports: one for a persistent daemon, one for a foreground bridge.
	freePort := func(t *testing.T) int {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		return p
	}
	daemonPort := freePort(t)
	fgPort := freePort(t)
	daemonLogFile := filepath.Join(base, "daemon.log")

	// 1. Start a persistent v1 background daemon bridge.
	startCmd := exec.CommandContext(t.Context(), binV1, "hc", "--hc-socket", fs.Socket(), "--port", strconv.Itoa(daemonPort), "--daemon", "--log", daemonLogFile)
	if out, err := startCmd.CombinedOutput(); err != nil {
		t.Fatalf("start v1 daemon: %v\n%s", err, out)
	}

	// 2. Start a v1 foreground bridge (must NOT be stopped by restartDaemons).
	fgCmd := exec.CommandContext(t.Context(), binV1, "hc", "--hc-socket", fs.Socket(), "--port", strconv.Itoa(fgPort))
	if err := fgCmd.Start(); err != nil {
		t.Fatalf("start v1 foreground: %v", err)
	}
	t.Cleanup(func() {
		_ = fgCmd.Process.Kill()
		_ = fgCmd.Wait()
	})

	// Wait until both bridges appear in herdrex ls --json.
	readLS := func(t *testing.T, bin string) []registry.Record {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, "ls", "--json").CombinedOutput()
		if err != nil {
			t.Fatalf("ls --json: %v\n%s", err, out)
		}
		var recs []registry.Record
		if err := json.Unmarshal(out, &recs); err != nil {
			t.Fatalf("unmarshal ls --json: %v\n%s", err, out)
		}
		return recs
	}

	var before []registry.Record
	for deadline := time.Now().Add(10 * time.Second); ; {
		before = readLS(t, binV1)
		if len(before) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 2 bridges in ls --json, got %+v", before)
		}
		time.Sleep(50 * time.Millisecond)
	}

	var oldDaemon, oldFG registry.Record
	for _, r := range before {
		if r.Daemon {
			oldDaemon = r
		} else {
			oldFG = r
		}
	}
	if oldDaemon.PID == 0 || oldFG.PID == 0 {
		t.Fatalf("expected 1 daemon and 1 foreground bridge, got %+v", before)
	}
	if oldDaemon.Version != "v1.0.0" || oldFG.Version != "v1.0.0" {
		t.Fatalf("unexpected initial versions: daemon=%s fg=%s", oldDaemon.Version, oldFG.Version)
	}

	// 3. Dry-run prints stop + restart for daemon only and touches nothing.
	var dryOut bytes.Buffer
	if err := restartDaemons(t.Context(), regDir, binV2, true, &dryOut); err != nil {
		t.Fatalf("dry-run restartDaemons: %v", err)
	}
	if !strings.Contains(dryOut.String(), "$ "+shellWord(binV2)+" stop "+strconv.Itoa(oldDaemon.PID)) ||
		strings.Contains(dryOut.String(), strconv.Itoa(oldFG.PID)) {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut.String())
	}

	// 4. Real restartDaemons replaces the daemon on v2.0.0 and leaves foreground on v1.0.0.
	var restartOut bytes.Buffer
	if err := restartDaemons(t.Context(), regDir, binV2, false, &restartOut); err != nil {
		t.Fatalf("restartDaemons: %v\n%s", err, restartOut.String())
	}
	if !strings.Contains(restartOut.String(), "restarted daemon pid "+strconv.Itoa(oldDaemon.PID)) ||
		!strings.Contains(restartOut.String(), "foreground bridge pid "+strconv.Itoa(oldFG.PID)+" left running") {
		t.Fatalf("unexpected restart output:\n%s", restartOut.String())
	}

	after := readLS(t, binV2)
	if len(after) != 2 {
		t.Fatalf("expected 2 bridges after restart, got %+v", after)
	}
	var newDaemon, stillFG registry.Record
	for _, r := range after {
		if r.Daemon {
			newDaemon = r
		} else {
			stillFG = r
		}
	}
	if newDaemon.PID == 0 || newDaemon.PID == oldDaemon.PID {
		t.Fatalf("daemon PID did not change: old=%d new=%+v", oldDaemon.PID, newDaemon)
	}
	if newDaemon.Version != "v2.0.0" {
		t.Errorf("restarted daemon version = %q, want v2.0.0", newDaemon.Version)
	}
	wantURL := "http://127.0.0.1:" + strconv.Itoa(daemonPort)
	if len(newDaemon.URLs) == 0 || newDaemon.URLs[0] != wantURL {
		t.Errorf("restarted daemon URLs = %v, want %s", newDaemon.URLs, wantURL)
	}
	if newDaemon.Log != daemonLogFile {
		t.Errorf("restarted daemon log = %q, want %q", newDaemon.Log, daemonLogFile)
	}
	if stillFG.PID != oldFG.PID || stillFG.Version != "v1.0.0" || stillFG.Daemon {
		t.Errorf("foreground bridge should be untouched: got %+v, want pid=%d v1.0.0", stillFG, oldFG.PID)
	}

	// 5. A daemon record marked owns_server (--new/--start) is left running untouched.
	ownedRec := newDaemon
	ownedRec.OwnsServer = true
	if _, err := registry.Write(regDir, ownedRec); err != nil {
		t.Fatal(err)
	}
	var ownedOut bytes.Buffer
	if err := restartDaemons(t.Context(), regDir, binV2, false, &ownedOut); err != nil {
		t.Fatalf("restartDaemons with owns_server: %v", err)
	}
	if !strings.Contains(ownedOut.String(), "leaving daemon pid "+strconv.Itoa(newDaemon.PID)) {
		t.Errorf("expected owns_server skip notice, got:\n%s", ownedOut.String())
	}

	// 6. herdrex update --restart=false leaves daemons untouched.
	ran := stubUpdate(t, "", "")
	var cmdOut bytes.Buffer
	cmd := command()
	cmd.SetOut(&cmdOut)
	cmd.SetArgs([]string{"update", "--channel", "go", "--restart=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update --restart=false: %v\n%s", err, cmdOut.String())
	}
	if len(*ran) != 1 || !strings.Contains(cmdOut.String(), "--restart=false") {
		t.Errorf("unexpected --restart=false result: ran=%v out=%q", *ran, cmdOut.String())
	}
	afterSkip := readLS(t, binV2)
	foundSame := false
	for _, r := range afterSkip {
		if r.PID == newDaemon.PID {
			foundSame = true
		}
	}
	if !foundSame {
		t.Errorf("daemon pid %d should still be running after --restart=false, got %+v", newDaemon.PID, afterSkip)
	}

	// 7. Rewrite the running daemon's record to legacy 0.1.0 shape (no "daemon" or "args", only "log")
	// and verify `binV2 restart <pid>` upgrades it cleanly while `binV2 restart <fgPID>` refuses cleanly.
	legacyJSON := `{"pid":` + strconv.Itoa(newDaemon.PID) + `,"version":"0.1.0","started_at":"2026-12-17T06:29:20Z","urls":["` + wantURL + `"],"backend":"hc","herdr_socket":"` + fs.Socket() + `","log":"` + daemonLogFile + `"}`
	if err := os.WriteFile(filepath.Join(regDir, strconv.Itoa(newDaemon.PID)+".json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fgRestartCmd := exec.CommandContext(t.Context(), binV2, "restart", strconv.Itoa(oldFG.PID))
	if out, err := fgRestartCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "runs in the foreground") {
		t.Fatalf("restart foreground pid = (%v, %q), want foreground refusal", err, out)
	}
	byPIDCmd := exec.CommandContext(t.Context(), binV2, "restart", strconv.Itoa(newDaemon.PID))
	byPIDOut, err := byPIDCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("binV2 restart <legacyPID>: %v\n%s", err, byPIDOut)
	}
	afterLegacy := readLS(t, binV2)
	var upgradedLegacy registry.Record
	for _, r := range afterLegacy {
		if r.Daemon {
			upgradedLegacy = r
		}
	}
	if upgradedLegacy.PID == 0 || upgradedLegacy.PID == newDaemon.PID || upgradedLegacy.Version != "v2.0.0" {
		t.Fatalf("legacy daemon not upgraded by `herdrex restart <pid>`: got %+v", upgradedLegacy)
	}
	if len(upgradedLegacy.URLs) == 0 || upgradedLegacy.URLs[0] != wantURL || upgradedLegacy.Log != daemonLogFile {
		t.Fatalf("legacy daemon lost URL/log on restart: %+v", upgradedLegacy)
	}

	// 8. defaultPostUpdateRestart delegates to `<binV2> restart --outdated --quiet-empty`.
	outdatedRec := upgradedLegacy
	outdatedRec.Version = "v1.0.0"
	if _, err := registry.Write(regDir, outdatedRec); err != nil {
		t.Fatal(err)
	}
	var postOut bytes.Buffer
	if err := defaultPostUpdateRestart(t.Context(), regDir, binV2, false, &postOut); err != nil {
		t.Fatalf("defaultPostUpdateRestart: %v\n%s", err, postOut.String())
	}
	if !strings.Contains(postOut.String(), "restarted daemon pid "+strconv.Itoa(upgradedLegacy.PID)) {
		t.Fatalf("expected delegated restart output, got:\n%s", postOut.String())
	}
}
