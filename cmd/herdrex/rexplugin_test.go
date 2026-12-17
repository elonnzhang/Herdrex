package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr/cli"
)

// install adds the block once, a second install replaces it in place, and
// uninstall takes it out and leaves the rest of init.lua as it was.
func TestWithBlock(t *testing.T) {
	user := "-- mine\nrex.bind(\"cmd+k\", \"pane.close\")\n"
	b1 := pluginBlock("/c/plugins/herdrex/init.lua", "/bin/herdrex", "", "", false)
	b2 := pluginBlock("/c/plugins/herdrex/init.lua", "/opt/herdrex", "alt+cmd+h", "hx", true)
	bEmptyPrefix := pluginBlock("/c/plugins/herdrex/init.lua", "/bin/herdrex", "", "", true)
	if strings.Contains(b1, "prefix =") {
		t.Fatalf("default pluginBlock unexpectedly wrote prefix:\n%s", b1)
	}
	if !strings.Contains(bEmptyPrefix, `prefix = ""`) {
		t.Fatalf("empty-prefix pluginBlock missing prefix = \"\":\n%s", bEmptyPrefix)
	}

	once, err := withBlock(user, b1)
	if err != nil || once != user+"\n"+b1 {
		t.Fatalf("install: %q %v", once, err)
	}
	after := once + "require(\"annotate\").setup()\n"
	twice, err := withBlock(after, b2)
	if err != nil || strings.Count(twice, pluginBegin) != 1 || !strings.Contains(twice, `"/opt/herdrex"`) ||
		!strings.Contains(twice, `key = "alt+cmd+h"`) || !strings.Contains(twice, `prefix = "hx"`) || !strings.HasSuffix(twice, "require(\"annotate\").setup()\n") {
		t.Fatalf("reinstall: %q %v", twice, err)
	}
	gone, err := withBlock(twice, "")
	if err != nil || gone != user+"\nrequire(\"annotate\").setup()\n" {
		t.Fatalf("uninstall: %q %v", gone, err)
	}
	if got, _ := withBlock(user, ""); got != user {
		t.Fatalf("uninstall without a block changed init.lua: %q", got)
	}
	if got, _ := withBlock("", b1); got != b1 {
		t.Fatalf("install into an empty file: %q", got)
	}
	if got, _ := withBlock("x = 1", b1); got != "x = 1\n\n"+b1 {
		t.Fatalf("install after a line without newline: %q", got)
	}
	if _, err := withBlock(user+pluginBegin+"\nhalf\n", b1); err == nil {
		t.Fatal("a block without its end was replaced")
	}

	// pluginEnd embedded inside --prefix or --key must not truncate init.lua on reinstall or uninstall.
	bLiteralEnd := pluginBlock("/c/plugins/herdrex/init.lua", "/bin/herdrex", pluginEnd, pluginEnd, true)
	withLiteralEnd, err := withBlock(user, bLiteralEnd)
	if err != nil {
		t.Fatalf("install with literal pluginEnd: %v", err)
	}
	withTrailing := withLiteralEnd + "require(\"after\").setup()\n"
	replaced, err := withBlock(withTrailing, b1)
	if err != nil || replaced != user+"\n"+b1+"require(\"after\").setup()\n" {
		t.Fatalf("reinstall after literal pluginEnd:\ngot:  %q\nwant: %q\nerr:  %v", replaced, user+"\n"+b1+"require(\"after\").setup()\n", err)
	}
	removed, err := withBlock(withTrailing, "")
	if err != nil || removed != user+"\nrequire(\"after\").setup()\n" {
		t.Fatalf("uninstall after literal pluginEnd:\ngot:  %q\nwant: %q\nerr:  %v", removed, user+"\nrequire(\"after\").setup()\n", err)
	}

	// Trailing text on a pluginEnd line is not treated as the end marker; EOF without trailing newline is.
	tricky := user + pluginBegin + "\n" + pluginEnd + " extra\n" + pluginEnd
	if got, err := withBlock(tricky, b1); err != nil || got != user+b1 {
		t.Fatalf("whole-line pluginEnd at EOF: got %q err %v", got, err)
	}
}

// Paths with quotes, backslashes and control characters stay one Lua string.
func TestLuaString(t *testing.T) {
	for in, want := range map[string]string{
		`/Users/a b/herdrex`: `"/Users/a b/herdrex"`,
		`a"b\c`:              `"a\"b\\c"`,
		"a\nb\tc":            `"a\nb\009c"`,
	} {
		if got := luaString(in); got != want {
			t.Errorf("luaString(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestLocalRexEnvAndInstallConfig(t *testing.T) {
	t.Setenv("REX_SERVER", "http://127.0.0.1:9")
	t.Setenv("REX_CLIENT", "client:remote")
	t.Setenv("REX_SESSION", "session:remote")
	t.Setenv("REX_BLOCK", "block:remote")
	t.Setenv("REX_CONFIG", "/tmp/isolated-rex/init.lua")

	env := localRexEnv()
	for _, forbidden := range []string{"REX_SERVER=", "REX_CLIENT=", "REX_SESSION=", "REX_BLOCK="} {
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, forbidden) }) {
			t.Errorf("localRexEnv kept %s", forbidden)
		}
	}
	if !slices.Contains(env, "REX_CONFIG=/tmp/isolated-rex/init.lua") {
		t.Errorf("localRexEnv dropped REX_CONFIG")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "rex", "init.lua")
	pluginPath := filepath.Join(dir, "rex", "plugins", "herdrex", "init.lua")

	var out bytes.Buffer
	cmd := command()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"rex", "install", "--config", cfgPath, "--key", "alt+cmd+h", "--no-reload"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rex install: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(pluginPath); err != nil {
		t.Fatalf("plugin not written at %s: %v", pluginPath, err)
	}
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", cfgPath, err)
	}
	cfgText := string(cfgBytes)
	if !strings.Contains(cfgText, "dofile(") || !strings.Contains(cfgText, "-- plugin: ") || strings.Contains(cfgText, "pcall") || strings.Contains(cfgText, "rex.log") {
		t.Fatalf("unexpected init.lua block:\n%s", cfgText)
	}

	if rex, err := rexBin(); err == nil {
		chk := exec.CommandContext(t.Context(), rex, "--autostart=false", "config", "check", cfgPath, "--json")
		chk.Env = localRexEnv()
		chkOut, err := chk.CombinedOutput()
		if err != nil {
			t.Fatalf("offline rex config check %s: %v\n%s", cfgPath, err, chkOut)
		}
		var check struct {
			Actions []struct {
				Name     string `json:"name"`
				Title    string `json:"title"`
				Keywords string `json:"keywords"`
			} `json:"actions"`
			Diagnostics []any `json:"diagnostics"`
		}
		if err := json.Unmarshal(chkOut, &check); err != nil {
			t.Fatalf("decode rex config check json: %v\n%s", err, chkOut)
		}
		if len(check.Diagnostics) != 0 {
			t.Fatalf("config check diagnostics: %v", check.Diagnostics)
		}
		byName := map[string]struct{ title, keywords string }{}
		var names []string
		for _, a := range check.Actions {
			names = append(names, a.Name)
			byName[a.Name] = struct{ title, keywords string }{a.Title, a.Keywords}
		}
		for _, want := range []string{
			"herdrex_start",
			"herdrex_list",
			"herdrex_stop",
			"herdrex_herdr_tui",
			"herdrex_hc_ls",
			"herdrex_hc_ls_all",
			"herdrex_hc_rm",
			"herdrex_hc_prune",
		} {
			if !slices.Contains(names, want) {
				t.Fatalf("missing action %q in %v", want, names)
			}
			got := byName[want]
			if !strings.HasPrefix(got.title, "hix: ") {
				t.Errorf("action %s title = %q, want prefix %q", want, got.title, "hix: ")
			}
			for _, kw := range []string{"hix", "hx", "hrx", "herdrex"} {
				if !strings.Contains(got.keywords, kw) {
					t.Errorf("action %s keywords = %q, missing %q", want, got.keywords, kw)
				}
			}
		}
	}

	out.Reset()
	cmd = command()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"rex", "uninstall", "--config", cfgPath, "--no-reload"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rex uninstall: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(pluginPath); !os.IsNotExist(err) {
		t.Fatalf("plugin still exists after uninstall: %v", err)
	}
	cfgBytes, err = os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read %s after uninstall: %v", cfgPath, err)
	}
	if strings.Contains(string(cfgBytes), pluginBegin) || strings.Contains(string(cfgBytes), pluginEnd) {
		t.Fatalf("init.lua still contains herdrex block:\n%s", cfgBytes)
	}
}

func TestRexInstallEmptyPrefix(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "rex", "init.lua")

	var out bytes.Buffer
	cmd := command()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"rex", "install", "--config", cfgPath, "--prefix", "", "--no-reload"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rex install --prefix \"\": %v\n%s", err, out.String())
	}

	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", cfgPath, err)
	}
	cfgText := string(cfgBytes)
	if !strings.Contains(cfgText, `prefix = ""`) {
		t.Fatalf("init.lua missing prefix = \"\":\n%s", cfgText)
	}

	if rex, err := rexBin(); err == nil {
		chk := exec.CommandContext(t.Context(), rex, "--autostart=false", "config", "check", cfgPath, "--json")
		chk.Env = localRexEnv()
		chkOut, err := chk.CombinedOutput()
		if err != nil {
			t.Fatalf("offline rex config check %s: %v\n%s", cfgPath, err, chkOut)
		}
		var check struct {
			Actions []struct {
				Name  string `json:"name"`
				Title string `json:"title"`
			} `json:"actions"`
			Diagnostics []any `json:"diagnostics"`
		}
		if err := json.Unmarshal(chkOut, &check); err != nil {
			t.Fatalf("decode rex config check json: %v\n%s", err, chkOut)
		}
		if len(check.Diagnostics) != 0 {
			t.Fatalf("config check diagnostics: %v", check.Diagnostics)
		}
		byName := map[string]string{}
		for _, a := range check.Actions {
			byName[a.Name] = a.Title
		}
		for _, want := range []string{
			"herdrex_start",
			"herdrex_list",
			"herdrex_stop",
			"herdrex_herdr_tui",
			"herdrex_hc_ls",
			"herdrex_hc_ls_all",
			"herdrex_hc_rm",
			"herdrex_hc_prune",
		} {
			title, ok := byName[want]
			if !ok {
				t.Fatalf("missing action %q in %v", want, byName)
			}
			if strings.HasPrefix(title, "hix: ") {
				t.Errorf("action %s title = %q, want no \"hix: \" prefix", want, title)
			}
		}
	}
}

// TestRexPluginLive exercises herdrex rex install and the Rex Lua plugin
// actions against an isolated Rex server and isolated Herdr server in /tmp.
func TestRexPluginLive(t *testing.T) {
	rexBin := os.Getenv("REX_TEST_BIN")
	herdrBin := os.Getenv("HERDR_TEST_BIN")
	if rexBin == "" || herdrBin == "" {
		t.Skip("set REX_TEST_BIN and HERDR_TEST_BIN to run isolated plugin tests")
	}

	// Short path under /tmp so macOS Unix socket paths stay well under 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "hxp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	homeDir := filepath.Join(dir, "h")
	cfgDir := filepath.Join(dir, "c")
	stateDir := filepath.Join(dir, "s")
	cacheDir := filepath.Join(dir, "k")
	binDir := filepath.Join(dir, "bin")
	localBinDir := filepath.Join(homeDir, ".local", "bin")
	for _, d := range []string{
		homeDir, stateDir, cacheDir, binDir, localBinDir,
		filepath.Join(cfgDir, "herdr"),
		filepath.Join(cfgDir, "rex"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	herdrexBin := filepath.Join(binDir, "herdrex")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", herdrexBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build herdrex: %v\n%s", err, out)
	}
	if err := os.Symlink(rexBin, filepath.Join(binDir, "rex")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(herdrBin, filepath.Join(binDir, "herdr")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(herdrBin, filepath.Join(localBinDir, "herdr")); err != nil {
		t.Fatal(err)
	}

	herdrSocket := filepath.Join(cfgDir, "herdr", "herdr.sock")
	initLua := filepath.Join(cfgDir, "rex", "init.lua")
	if err := os.WriteFile(filepath.Join(cfgDir, "herdr", "config.toml"),
		[]byte("[update]\nversion_check = false\nmanifest_check = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(initLua, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "REX_") || strings.HasPrefix(kv, "HERDR_") ||
			strings.HasPrefix(kv, "XDG_") || strings.HasPrefix(kv, "HOME=") ||
			strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "SHELL=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+cfgDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CACHE_HOME="+cacheDir,
		"HERDR_SOCKET_PATH="+herdrSocket,
		"SHELL=/bin/sh",
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)

	// Start isolated Rex server.
	rexLog, err := os.Create(filepath.Join(dir, "rex.log"))
	if err != nil {
		t.Fatal(err)
	}
	rexSrv := exec.Command(rexBin, "server", "run", "--restore=false", "--config", initLua)
	rexSrv.Env = env
	rexSrv.Stdout, rexSrv.Stderr = rexLog, rexLog
	if err := rexSrv.Start(); err != nil {
		rexLog.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rexSrv.Process.Signal(syscall.SIGTERM)
		rexSrv.Wait()
		rexLog.Close()
	})
	for deadline := time.Now().Add(15 * time.Second); ; {
		st := exec.Command(rexBin, "--autostart=false", "server", "status", "--json")
		st.Env = env
		out, err := st.Output()
		var status struct {
			HostID string `json:"host_id"`
		}
		if err == nil && json.Unmarshal(out, &status) == nil && status.HostID != "" {
			break
		}
		if time.Now().After(deadline) {
			logBytes, _ := os.ReadFile(rexLog.Name())
			t.Fatalf("isolated rex server did not start: %v\n%s", err, logBytes)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Start isolated Herdr server for source=default.
	herdrCLI := &cli.CLI{Bin: filepath.Join(binDir, "herdr"), Env: env}
	herdrSrv, err := herdrCLI.StartServer(t.Context())
	if err != nil {
		t.Fatalf("start isolated herdr: %v", err)
	}
	t.Cleanup(func() {
		if err := herdrSrv.Stop(context.Background()); err != nil {
			t.Errorf("stop isolated herdr: %v", err)
		}
	})

	// Stop any bridge daemons started inside this test's isolated state dir first on cleanup.
	t.Cleanup(func() {
		c := exec.Command(herdrexBin, "stop", "--all", "--wait", "10s")
		c.Env = env
		_ = c.Run()
	})

	runCmd := func(t *testing.T, extraEnv []string, bin string, args ...string) []byte {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...)
		c.Env = append(slices.Clone(env), extraEnv...)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", filepath.Base(bin), strings.Join(args, " "), err, out)
		}
		return out
	}

	runRexJSON := func(t *testing.T, out any, args ...string) {
		t.Helper()
		argv := append([]string{"--autostart=false", "--color=never"}, args...)
		c := exec.CommandContext(t.Context(), rexBin, argv...)
		c.Env = env
		var stderr bytes.Buffer
		c.Stderr = &stderr
		b, err := c.Output()
		if err != nil {
			t.Fatalf("rex %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatalf("rex %s decode %s: %v", strings.Join(args, " "), b, err)
			}
		}
	}

	// 1. herdrex rex install works despite bogus REX_SERVER and reloads the isolated Rex server.
	installOut := runCmd(t, []string{"REX_SERVER=http://127.0.0.1:9"}, herdrexBin, "rex", "install", "--key", "alt+cmd+h")
	if !strings.Contains(string(installOut), initLua) || !strings.Contains(string(installOut), "reloaded the Rex config") {
		t.Fatalf("unexpected install output:\n%s", installOut)
	}
	var check struct {
		Actions []struct {
			Name string `json:"name"`
		} `json:"actions"`
		Diagnostics []any `json:"diagnostics"`
	}
	runRexJSON(t, &check, "config", "check", initLua, "--json")
	if len(check.Diagnostics) != 0 {
		t.Fatalf("config check diagnostics: %v", check.Diagnostics)
	}
	var actionNames []string
	for _, a := range check.Actions {
		actionNames = append(actionNames, a.Name)
	}
	for _, want := range []string{
		"herdrex_start",
		"herdrex_list",
		"herdrex_stop",
		"herdrex_herdr_tui",
		"herdrex_hc_ls",
		"herdrex_hc_ls_all",
		"herdrex_hc_rm",
		"herdrex_hc_prune",
	} {
		if !slices.Contains(actionNames, want) {
			t.Fatalf("missing action %q in %v", want, actionNames)
		}
	}

	// 2. Load errors in plugins/herdrex/init.lua are no longer swallowed by pcall + rex.log.
	pluginFile := filepath.Join(cfgDir, "rex", "plugins", "herdrex", "init.lua")
	if err := os.WriteFile(pluginFile, []byte(`error("boom")`), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenCheck := exec.CommandContext(t.Context(), rexBin, "--autostart=false", "config", "check", initLua)
	brokenCheck.Env = env
	if out, err := brokenCheck.CombinedOutput(); err == nil {
		t.Fatalf("expected rex config check to fail on broken plugin, got ok:\n%s", out)
	}
	// Re-install and reload cleanly.
	runCmd(t, nil, herdrexBin, "rex", "install", "--key", "alt+cmd+h")

	// 3. source=default reuses the existing local default bridge instead of spawning a duplicate.
	type startRes struct {
		PID int    `json:"pid"`
		URL string `json:"url"`
	}
	var s1, s2 startRes
	runRexJSON(t, &s1, "do", "herdrex_start", "source=default", "--json")
	if s1.PID <= 0 || s1.URL == "" {
		t.Fatalf("first herdrex_start default = %+v", s1)
	}
	runRexJSON(t, &s2, "do", "herdrex_start", "source=default", "--json")
	if s2.PID != s1.PID || s2.URL != s1.URL {
		t.Fatalf("second herdrex_start default = %+v, want reuse of %+v", s2, s1)
	}

	// 4. source=new starts a second bridge; herdrex_herdr_tui reuses per bridge and separates bridges.
	var sNew startRes
	runRexJSON(t, &sNew, "do", "herdrex_start", "source=new", "--json")
	if sNew.PID <= 0 || sNew.PID == s1.PID {
		t.Fatalf("herdrex_start new = %+v, want distinct pid from %d", sNew, s1.PID)
	}

	var sess struct {
		SessionID string `json:"session_id"`
	}
	runRexJSON(t, &sess, "new", "local", "--json")
	if sess.SessionID == "" {
		t.Fatal("rex new local returned empty session_id")
	}

	type tuiRes struct {
		LayerID     string `json:"layer_id"`
		HerdrSocket string `json:"herdr_socket"`
		Reused      bool   `json:"reused"`
	}
	var t1, t1Again, t2 tuiRes
	runRexJSON(t, &t1, "do", "-s", sess.SessionID, "herdrex_herdr_tui", "pid="+strconv.Itoa(s1.PID), "--json")
	if t1.LayerID == "" || t1.Reused || t1.HerdrSocket != herdrSocket {
		t.Fatalf("first TUI for default bridge = %+v", t1)
	}
	runRexJSON(t, &t1Again, "do", "-s", sess.SessionID, "herdrex_herdr_tui", "pid="+strconv.Itoa(s1.PID), "--json")
	if t1Again.LayerID != t1.LayerID || !t1Again.Reused {
		t.Fatalf("second TUI for default bridge = %+v, want reuse of %s", t1Again, t1.LayerID)
	}
	runRexJSON(t, &t2, "do", "-s", sess.SessionID, "herdrex_herdr_tui", "pid="+strconv.Itoa(sNew.PID), "--json")
	if t2.LayerID == "" || t2.LayerID == t1.LayerID || t2.Reused {
		t.Fatalf("TUI for second bridge = %+v, want distinct non-reused layer from %s", t2, t1.LayerID)
	}

	// 5. herdrex_stop stops all bridges in the isolated registry cleanly.
	var stopRes struct {
		Stopped string `json:"stopped"`
	}
	runRexJSON(t, &stopRes, "do", "herdrex_stop", "all=true", "--json")
	lsOut := runCmd(t, nil, herdrexBin, "ls", "--json")
	var remaining []map[string]any
	if err := json.Unmarshal(lsOut, &remaining); err != nil || len(remaining) != 0 {
		t.Fatalf("herdrex ls after stop all = %s (err=%v), want []", lsOut, err)
	}
}
