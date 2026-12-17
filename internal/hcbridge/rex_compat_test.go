package hcbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func dialTestBridge(t *testing.T, b *Bridge) (*rexcli.Conn, string) {
	t.Helper()
	ts := httptest.NewServer(b.Handler())
	t.Cleanup(ts.Close)
	c, err := rexcli.Dial(t.Context(), ts.URL, &rexcli.Options{Kind: "cli", Name: "rex-compat-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, ts.URL
}

func TestRexHostIdentityAcrossRestarts(t *testing.T) {
	type identity struct {
		Host     string `json:"host_id"`
		Instance string `json:"instance_id"`
	}
	read := func(coreID, scope string) identity {
		t.Helper()
		fs, err := hc.NewFakeServer(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fs.Close() })
		b := New(hc.NewSocketClient(fs.Socket()), coreID, scope)
		t.Cleanup(b.Close)
		c, _ := dialTestBridge(t, b)
		var status struct {
			identity
			StartedAt string `json:"started_at"`
			Tailscale struct {
				State               string `json:"state"`
				AllowTailnetMembers bool   `json:"allow_tailnet_members"`
			} `json:"tailscale"`
			Config struct {
				Generation int    `json:"generation"`
				Hash       string `json:"hash"`
			} `json:"config"`
		}
		var keymap struct {
			Actions []any `json:"actions"`
			Config  struct {
				Instance   string `json:"instance_id"`
				Generation int    `json:"generation"`
				Exists     bool   `json:"exists"`
			} `json:"config"`
		}
		if err := c.Call(t.Context(), "server.status", nil, &status); err != nil {
			t.Fatal(err)
		}
		if err := c.Call(t.Context(), "client.keymap", nil, &keymap); err != nil {
			t.Fatal(err)
		}
		if status.Host == "" || status.Instance == "" || keymap.Config.Instance != status.Instance {
			t.Fatalf("server.status = %+v, client.keymap = %+v", status, keymap)
		}
		if status.Tailscale.State != "disabled" || status.Config.Generation != 1 || strings.Contains(status.StartedAt, ".") {
			t.Fatalf("unexpected Rex.app status schema: %+v", status)
		}
		if _, err := time.Parse(time.RFC3339, status.StartedAt); err != nil {
			t.Fatalf("started_at %q is not strict RFC3339: %v", status.StartedAt, err)
		}
		return status.identity
	}
	first := read("core-one", "")
	restarted := read("core-one", "")
	otherCore := read("core-two", "")
	otherScope := read("core-one", "gpu")
	if first.Host != restarted.Host || first.Host == otherCore.Host || first.Host == otherScope.Host {
		t.Fatalf("host IDs: first=%v restarted=%v otherCore=%v otherScope=%v", first, restarted, otherCore, otherScope)
	}
	if first.Instance == restarted.Instance || first.Instance == otherCore.Instance {
		t.Fatalf("instance IDs should differ across restarts: first=%v restarted=%v otherCore=%v", first, restarted, otherCore)
	}
}

func TestRexHelpParity(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	b := New(hc.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer b.Close()
	c, url := dialTestBridge(t, b)

	type method struct {
		Name       string          `json:"name"`
		ArgsSchema json.RawMessage `json:"args_schema"`
	}
	type doc struct {
		Methods    []method `json:"methods"`
		BlockTypes []struct {
			Creator string   `json:"creator"`
			Methods []method `json:"methods"`
		} `json:"block_types"`
		HTTP map[string]string `json:"http"`
	}
	var control, httpHelp doc
	if err := c.Call(t.Context(), "help.all", nil, &control); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/api/help", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&httpHelp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || httpHelp.HTTP["help_path"] != "/api/help" || control.HTTP != nil || len(control.Methods) != len(httpHelp.Methods) {
		t.Fatalf("HTTP and control discovery disagree: status=%d control=%d http=%d", resp.StatusCode, len(control.Methods), len(httpHelp.Methods))
	}
	for _, h := range []doc{control, httpHelp} {
		if !slices.ContainsFunc(h.Methods, func(m method) bool { return m.Name == "help.all" }) ||
			!slices.ContainsFunc(h.Methods, func(m method) bool { return m.Name == "server.stop" }) ||
			!slices.ContainsFunc(h.Methods, func(m method) bool { return m.Name == "client.perform" }) {
			t.Fatal("help.all did not match registered control methods")
		}
		if len(h.BlockTypes) != 1 || h.BlockTypes[0].Creator != rex.TerminalCreator {
			t.Fatal("help.all did not advertise terminal creator")
		}
		if !slices.ContainsFunc(h.BlockTypes[0].Methods, func(m method) bool { return m.Name == "upload_begin" && len(m.ArgsSchema) > 0 }) {
			t.Fatal("help.all missing upload_begin terminal method")
		}
	}
	if rexPath, err := exec.LookPath("rex"); err == nil {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if ver, err := exec.CommandContext(ctx, rexPath, "version").Output(); err == nil && strings.HasPrefix(string(ver), "rex ") {
			out, err := exec.CommandContext(ctx, rexPath, "--autostart=false", "-S", url, "api", "list", "--json").Output()
			if err != nil {
				t.Fatalf("rex api list: %v", err)
			}
			var fromCLI doc
			if err := json.Unmarshal(out, &fromCLI); err != nil || len(fromCLI.Methods) != len(control.Methods) {
				t.Fatalf("rex api list returned %d methods, want %d (err=%v)", len(fromCLI.Methods), len(control.Methods), err)
			}
		}
	}
}

func TestRexMultiWindowCreateOptionsSplitAndKeepLast(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	b := New(hc.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer b.Close()
	c, _ := dialTestBridge(t, b)

	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
			Revision int      `json:"revision"`
		} `json:"initial_windows"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{
		"label": "dev",
		"initial_windows": []any{
			map[string]any{
				"window_label": "editor",
				"layout": map[string]any{
					"split": map[string]any{
						"direction": "horizontal",
						"ratio":     0.6,
						"before": map[string]any{
							"block": map[string]any{
								"flavor": rex.ShellFlavor,
								"options": map[string]any{
									"cwd":           "/tmp/a",
									"command":       []any{"sh", "-c", "echo hi"},
									"env":           map[string]any{"FOO": "bar"},
									"path_prepend":  []any{"/opt/bin"},
									"theme":         map[string]any{"foreground": "#ffffff"},
									"initial_input": "hello\n",
								},
							},
						},
						"after": map[string]any{
							"block": map[string]any{
								"flavor":  rex.ShellFlavor,
								"options": map[string]any{"cwd": "/tmp/b"},
							},
						},
					},
				},
			},
			map[string]any{
				"window_label": "logs",
				"layout": map[string]any{
					"block": map[string]any{
						"flavor":  rex.ShellFlavor,
						"options": map[string]any{"cwd": "/var/log"},
					},
				},
			},
		},
	}, &created); err != nil {
		t.Fatalf("session.create: %v", err)
	}
	if len(created.InitialWindows) != 2 {
		t.Fatalf("got %d initial_windows, want 2", len(created.InitialWindows))
	}
	if len(created.InitialWindows[0].BlockIDs) != 2 || len(created.InitialWindows[1].BlockIDs) != 1 {
		t.Fatalf("unexpected block_ids: %+v", created.InitialWindows)
	}
	b0 := created.InitialWindows[0].BlockIDs[0]
	if th := b.theme(b0); th["foreground"] != "#ffffff" {
		t.Fatalf("theme not recorded: %v", th)
	}
	addr0, err := b.hcID(b0, "block")
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := fs.TerminalSnapshot(addr0)
	if !ok || snap.CWD != "/tmp/a" || !slices.Equal(snap.Argv, []string{"sh", "-c", "echo hi"}) {
		t.Fatalf("snap0 = %+v, ok=%v", snap, ok)
	}
	if !hc.DrainUntil(2*time.Second, func() bool { return strings.Contains(string(fs.Input(addr0)), "hello\n") }) {
		t.Fatalf("initial_input did not reach hc: %q", string(fs.Input(addr0)))
	}

	// split: anchor must return not_supported.
	var re *rex.Error
	err = c.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": created.SessionID,
		"anchor_id":  "split:abc",
		"direction":  "horizontal",
		"side":       "after",
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, nil)
	if !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("new_split split anchor: err=%v, want not_supported", err)
	}

	// Create a 1-block session and verify keep_last: true returns 409 conflict.
	var solo struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{"label": "solo"}, &solo); err != nil {
		t.Fatal(err)
	}
	err = c.Call(t.Context(), "block.close", map[string]any{
		"session_id": solo.SessionID,
		"block_id":   solo.InitialWindows[0].BlockIDs[0],
		"keep_last":  true,
	}, nil)
	if !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("block.close keep_last on sole pane: err=%v, want conflict(409)", err)
	}
}

func TestHardenedInputEncodersAndModes(t *testing.T) {
	// Single-pass paste sanitizer strips ESC and C1 (raw 0x9b and UTF-8 U+009B)
	// while keeping valid UTF-8 CJK/emoji intact.
	in := "hi\x1b[201~bad\x9b201~utf8\u009b中文🚀"
	got := string(encodePasteFor(in, false))
	if strings.ContainsRune(got, '\x1b') || strings.Contains(got, "\x9b") || strings.ContainsRune(got, '\u009b') {
		t.Fatalf("unsanitized paste output: %q", got)
	}
	if !strings.Contains(got, "中文🚀") {
		t.Fatalf("UTF-8 lost in paste output: %q", got)
	}
	bracketed := string(encodePasteFor("ok", true))
	if bracketed != "\x1b[200~ok\x1b[201~" {
		t.Fatalf("bracketed paste = %q", bracketed)
	}

	// DECSET 2004 tracking + RIS reset.
	var mt mouseModeTracker
	if mt.pasteEnabled() {
		t.Fatal("paste mode should start false")
	}
	mt.feed([]byte("\x1b[?2004;1000h"))
	if !mt.pasteEnabled() || !mt.enabled() {
		t.Fatal("expected paste & mouse modes enabled")
	}
	mt.feed([]byte("\x1bc"))
	if mt.pasteEnabled() || mt.enabled() {
		t.Fatal("expected RIS reset to clear paste & mouse modes")
	}

	// Shift+Tab with non-empty text still emits CSI Z.
	if seq := string(encodeRexKey(P{"key": "tab", "mods": "shift", "text": "\t"})); seq != "\x1b[Z" {
		t.Fatalf("Shift+Tab = %q, want \\x1b[Z", seq)
	}

	// Mouse 0-based x/y and motion drag vs hover.
	if seq := string(encodeMouseEvent(P{"action": "press", "button": "left", "x": 4.0, "y": 2.0})); seq != "\x1b[<0;5;3M" {
		t.Fatalf("mouse press = %q", seq)
	}
	if seq := string(encodeMouseEvent(P{"action": "motion", "buttons": map[string]any{"right": true}, "x": 1.0, "y": 1.0})); seq != "\x1b[<34;2;2M" {
		t.Fatalf("mouse motion drag = %q", seq)
	}
	if seq := string(encodeMouseEvent(P{"action": "motion", "x": 1.0, "y": 1.0})); seq != "\x1b[<35;2;2M" {
		t.Fatalf("mouse motion hover = %q", seq)
	}

	// Wheel ignores y coordinate when delta_y == 0 and rejects unknown delta_mode.
	if seq, err := encodeWheelEvent(P{"x": 3.0, "y": 10.0, "delta_x": 0.0, "delta_y": 0.0}); err != nil || len(seq) != 0 {
		t.Fatalf("wheel zero delta = (%q, %v), want empty", seq, err)
	}
	if seq, err := encodeWheelEvent(P{"x": 2.0, "y": 4.0, "delta_y": -1.0, "delta_mode": "line"}); err != nil || string(seq) != "\x1b[<64;3;5M" {
		t.Fatalf("wheel up = (%q, %v)", seq, err)
	}
	if _, err := encodeWheelEvent(P{"delta_y": 1.0, "delta_mode": "furlong"}); err == nil {
		t.Fatal("expected unknown delta_mode error")
	}
}

func TestHardenedLayoutOpsHistoryAndTargets(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hc.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	t.Cleanup(b.Close)

	// Seed a herdr.tab window + a wild cwd-grouped session.
	tTab := fs.AddTerminal(hc.Terminal{CWD: "/tmp/tabproj", Labels: map[string]string{"herdr.space": "sp1", "herdr.tab": "tab1"}})
	tWild := fs.AddTerminal(hc.Terminal{CWD: "/tmp/wildproj"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c, _ := dialTestBridge(t, b)

	w := b.snapshot()
	tabSK := w.SessOf[tTab]
	tabSID := b.IDs.Rex("session", tabSK)
	tabBID := b.IDs.Rex("block", tTab)

	// 1. Floating the sole tiled block must fail with 409 conflict.
	var re *rex.Error
	err = c.Call(t.Context(), "session.float_block", map[string]any{"session_id": tabSID, "block_id": tabBID}, nil)
	if !errors.As(err, &re) || re.Status != 409 {
		t.Fatalf("float sole tiled block: err=%v, want 409", err)
	}

	// 2. Splitting a herdr.tab window preserves herdr.tab so it stays 1 window.
	var splitRes struct {
		BlockIDs []string `json:"block_ids"`
		SplitIDs []string `json:"split_ids"`
	}
	if err := c.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": tabSID,
		"anchor_id":  tabBID,
		"direction":  "horizontal",
		"side":       "after",
		"layout":     map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &splitRes); err != nil {
		t.Fatalf("split herdr.tab: %v", err)
	}
	if len(splitRes.BlockIDs) != 1 || len(splitRes.SplitIDs) != 1 {
		t.Fatalf("splitRes = %+v", splitRes)
	}
	var view rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": tabSID}, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Windows) != 1 || len(view.Windows[0].Layers[0].Blocks) != 2 {
		t.Fatalf("herdr.tab split tore window apart: windows=%d blocks=%d", len(view.Windows), len(view.Windows[0].Layers[0].Blocks))
	}

	// 3. Float second block, then kill first (last tiled) block -> float auto-docks so Layers[0].Layout != nil.
	secondBID := splitRes.BlockIDs[0]
	if err := c.Call(t.Context(), "session.float_block", map[string]any{"session_id": tabSID, "block_id": secondBID}, nil); err != nil {
		t.Fatalf("float second block: %v", err)
	}
	if err := c.Call(t.Context(), "block.close", map[string]any{"session_id": tabSID, "block_id": tabBID}, nil); err != nil {
		t.Fatalf("close last tiled block: %v", err)
	}
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": tabSID}, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Windows) != 1 || view.Windows[0].Layers[0].Layout == nil || len(view.Windows[0].Layers) != 1 {
		t.Fatalf("expected float to auto-dock when last tiled block closed: %+v", view.Windows)
	}

	// 4. focus_history.reverse omits cursor when reversed=false (no history yet for wildSID).
	wildSK := w.SessOf[tWild]
	wildSID := b.IDs.Rex("session", wildSK)
	if err := c.Call(t.Context(), "session.attach", map[string]any{"session_id": wildSID}, nil); err != nil {
		t.Fatal(err)
	}
	var rev0 map[string]any
	if err := c.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": wildSID}, &rev0); err != nil {
		t.Fatal(err)
	}
	if rev0["reversed"] != false {
		t.Fatalf("initial reverse = %v", rev0)
	}
	if _, hasCursor := rev0["cursor"]; hasCursor {
		t.Fatalf("expected cursor omitted when reversed=false, got %v", rev0)
	}

	// 5. new_window in wild cwd-grouped session with a DIFFERENT cwd stays in the same session,
	// and focus_history.reverse round-trips focus between windows.
	var nwRes struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := c.Call(t.Context(), "session.new_window", map[string]any{
		"session_id": wildSID,
		"layout": map[string]any{
			"block": map[string]any{
				"flavor":  rex.ShellFlavor,
				"options": map[string]any{"cwd": "/tmp/completely-different-dir"},
			},
		},
	}, &nwRes); err != nil {
		t.Fatalf("new_window in wild cwd session: %v", err)
	}
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": wildSID}, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Windows) != 2 {
		t.Fatalf("wild cwd new_window split into another session: got %d windows", len(view.Windows))
	}

	if err := c.Call(t.Context(), "session.focus_window", map[string]any{"session_id": wildSID, "window_id": view.Windows[0].WindowID}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "session.focus_window", map[string]any{"session_id": wildSID, "window_id": view.Windows[1].WindowID}, nil); err != nil {
		t.Fatal(err)
	}
	var rev1 struct {
		Reversed bool   `json:"reversed"`
		WindowID string `json:"window_id"`
	}
	if err := c.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": wildSID}, &rev1); err != nil {
		t.Fatal(err)
	}
	if !rev1.Reversed || rev1.WindowID != view.Windows[0].WindowID {
		t.Fatalf("focus_history.reverse = %+v, want window %s", rev1, view.Windows[0].WindowID)
	}

	// 6. client.undo_close returns 400 with client_id and 404 without.
	err = c.Call(t.Context(), "client.undo_close", map[string]any{"client_id": "c1"}, nil)
	if !errors.As(err, &re) || re.Status != 400 {
		t.Fatalf("undo_close with client_id: err=%v, want 400", err)
	}
	err = c.Call(t.Context(), "client.undo_close", map[string]any{}, nil)
	if !errors.As(err, &re) || re.Status != 404 {
		t.Fatalf("undo_close without client_id: err=%v, want 404", err)
	}

	// 7. target.complete emits ordinal and 6-hex id completions.
	var comp struct {
		Completions []struct {
			Form  string `json:"form"`
			Value string `json:"value"`
		} `json:"completions"`
	}
	if err := c.Call(t.Context(), "target.complete", map[string]any{
		"kinds": []string{"window"},
		"scope": map[string]any{"session": wildSID},
	}, &comp); err != nil {
		t.Fatal(err)
	}
	hasOrd, hasID := false, false
	for _, it := range comp.Completions {
		if it.Form == "ordinal" && it.Value == "1" {
			hasOrd = true
		}
		if it.Form == "id" && len(it.Value) == 6 {
			hasID = true
		}
	}
	if !hasOrd || !hasID {
		t.Fatalf("expected ordinal and 6-hex id completions, got %+v", comp.Completions)
	}
}

func TestSessionCreateUnnamedUsesPathProjectName(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	// Simulate launchd-started herdr-core whose own process cwd is "/".
	fs.DefaultCWD = "/"

	homeDir := filepath.Join(t.TempDir(), "testuser")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(t.TempDir(), "Herdrex-hc")
	subDir := filepath.Join(repoDir, "internal", "hcbridge")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	client := hc.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	b.home = homeDir
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBridge(t, b)

	// 1. Unnamed local create with no cwd must start in $HOME (never "/") and name session "~".
	var r1 struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{}, &r1); err != nil {
		t.Fatalf("first unnamed session.create: %v", err)
	}
	addr1, err := b.hcID(r1.InitialWindows[0].BlockIDs[0], "block")
	if err != nil {
		t.Fatal(err)
	}
	if snap, ok := fs.TerminalSnapshot(addr1); !ok || snap.CWD != homeDir {
		t.Fatalf("unnamed local session CWD = %q (ok=%v), want $HOME %q (not /)", snap.CWD, ok, homeDir)
	}
	var v1 rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": r1.SessionID}, &v1); err != nil {
		t.Fatal(err)
	}
	if v1.Label != "~" {
		t.Fatalf("first unnamed session label = %q, want %q", v1.Label, "~")
	}

	// 2. Second unnamed local create gets "~-2" instead of random hex.
	var r2 struct {
		SessionID string `json:"session_id"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{}, &r2); err != nil {
		t.Fatalf("second unnamed session.create: %v", err)
	}
	var v2 rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": r2.SessionID}, &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Label != "~-2" {
		t.Fatalf("second unnamed session label = %q, want %q", v2.Label, "~-2")
	}

	// 3. Unnamed create with explicit options.cwd inside a Git repo uses repo name ("Herdrex-hc", then "Herdrex-hc-2").
	var r3, r4 struct {
		SessionID string `json:"session_id"`
	}
	cwdPayload := map[string]any{
		"initial_windows": []any{
			map[string]any{
				"layout": map[string]any{
					"block": map[string]any{
						"flavor":  rex.ShellFlavor,
						"options": map[string]any{"cwd": subDir},
					},
				},
			},
		},
	}
	if err := c.Call(t.Context(), "session.create", cwdPayload, &r3); err != nil {
		t.Fatalf("explicit-cwd unnamed session.create #1: %v", err)
	}
	var v3 rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": r3.SessionID}, &v3); err != nil {
		t.Fatal(err)
	}
	if v3.Label != "Herdrex-hc" {
		t.Fatalf("explicit-cwd unnamed session #1 label = %q, want %q", v3.Label, "Herdrex-hc")
	}
	if err := c.Call(t.Context(), "session.create", cwdPayload, &r4); err != nil {
		t.Fatalf("explicit-cwd unnamed session.create #2: %v", err)
	}
	var v4 rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": r4.SessionID}, &v4); err != nil {
		t.Fatal(err)
	}
	if v4.Label != "Herdrex-hc-2" {
		t.Fatalf("explicit-cwd unnamed session #2 label = %q, want %q", v4.Label, "Herdrex-hc-2")
	}

	// 4. Remote scoped bridge leaves cwd empty for hc to pick remote machine's home.
	fs.AddMachine(hc.Machine{Name: "gpu", Connected: true})
	fs.DefaultCWD = "/home/ubuntu/work"
	bGPU := New(client, fs.CoreID(), "gpu")
	bGPU.home = homeDir
	t.Cleanup(bGPU.Close)
	if err := bGPU.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	cGPU, _ := dialTestBridge(t, bGPU)
	var rGPU struct {
		SessionID string `json:"session_id"`
	}
	if err := cGPU.Call(t.Context(), "session.create", map[string]any{}, &rGPU); err != nil {
		t.Fatalf("remote unnamed session.create: %v", err)
	}
	var vGPU rex.View
	if err := cGPU.Call(t.Context(), "session.view", map[string]any{"session_id": rGPU.SessionID}, &vGPU); err != nil {
		t.Fatal(err)
	}
	if vGPU.Label != "work" {
		t.Fatalf("remote unnamed session label = %q, want %q", vGPU.Label, "work")
	}
}

func TestRound2HardeningRegressions(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	// 1. Seed a terminal with DECSET 2004 enabled BEFORE any hub or viewer opens.
	t1 := fs.AddTerminal(hc.Terminal{
		Address: "t1",
		ID:      "t1",
		CWD:     "/tmp/proj-clear",
		State:   "live",
	})
	fs.WriteOutput(t1, []byte("\x1b[?2004hready$ "))

	client := hc.NewSocketClient(fs.Socket())
	defer client.Close()
	b := New(client, fs.CoreID(), "")
	b.PersistDoc = false
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c, _ := dialTestBridge(t, b)
	w := b.snapshot()
	sk1 := w.SessOf[t1]
	sid1 := b.IDs.Rex("session", sk1)
	bid1 := b.IDs.Rex("block", t1)

	waitInputContains := func(addr string, offset int, sub string) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			raw := fs.Input(addr)
			if len(raw) >= offset && strings.Contains(string(raw[offset:]), sub) {
				return string(raw[offset:])
			}
			if time.Now().After(deadline) {
				got := ""
				if len(raw) >= offset {
					got = string(raw[offset:])
				}
				t.Fatalf("timed out waiting for %q in %s input; got %q", sub, addr, got)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Cold-hub paste must wait for initial paint and wrap in bracketed paste markers.
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": sid1,
		"block_id":   bid1,
		"event": map[string]any{
			"type":    "paste",
			"payload": map[string]any{"text": "line1\nline2"},
		},
	}, nil); err != nil {
		t.Fatalf("cold-hub paste: %v", err)
	}
	waitInputContains(t1, 0, "\x1b[200~line1\nline2\x1b[201~")

	// Open a Rex data stream and verify clear/reset broadcast to viewer without writing PTY stdin,
	// and preserve DECSET 2004 bracketed paste after reset.
	if err := c.Call(t.Context(), "session.attach", map[string]any{"session_id": sid1}, nil); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Terminal(t.Context(), sid1, bid1)
	if err != nil {
		t.Fatalf("c.Terminal: %v", err)
	}
	defer ds.Close()

	// Drain initial snapshot/resize/first-paint frame.
	gotPaint := make(chan []byte, 64)
	dsDone := make(chan struct{})
	go func() {
		defer close(dsDone)
		for {
			parts, rerr := ds.Read(t.Context())
			if rerr != nil {
				return
			}
			for _, pt := range parts {
				if len(pt.Output) > 0 {
					gotPaint <- bytes.Clone(pt.Output)
				}
			}
		}
	}()
	deadline := time.After(2 * time.Second)
	for saw := false; !saw; {
		select {
		case msg := <-gotPaint:
			if bytes.Contains(msg, []byte("ready$ ")) {
				saw = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial terminal paint")
		}
	}

	inputBefore := len(fs.Input(t1))
	if err := c.Call(t.Context(), "block.method", map[string]any{
		"session_id": sid1,
		"block_id":   bid1,
		"method":     "clear",
	}, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := c.Call(t.Context(), "block.method", map[string]any{
		"session_id": sid1,
		"block_id":   bid1,
		"method":     "reset",
	}, nil); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if len(fs.Input(t1)) != inputBefore {
		t.Fatalf("clear/reset wrote escape sequences into PTY stdin: %q", string(fs.Input(t1)[inputBefore:]))
	}
	var viewerBuf bytes.Buffer
	waitClear := time.After(2 * time.Second)
	for !bytes.Contains(viewerBuf.Bytes(), []byte("\x1b[2J\x1b[3J\x1b[H")) || !bytes.Contains(viewerBuf.Bytes(), []byte("\x1bc")) {
		select {
		case msg := <-gotPaint:
			viewerBuf.Write(msg)
		case <-waitClear:
			t.Fatalf("viewer stream missed clear/reset sequences: %q", viewerBuf.String())
		}
	}
	// Paste after reset must STILL use bracketed paste markers.
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": sid1,
		"block_id":   bid1,
		"event": map[string]any{
			"type":    "paste",
			"payload": map[string]any{"text": "after-reset"},
		},
	}, nil); err != nil {
		t.Fatalf("paste after reset: %v", err)
	}
	waitInputContains(t1, inputBefore, "\x1b[200~after-reset\x1b[201~")

	// 2. Fast-exit observer output drain: write trailing output then immediately exit;
	// every byte must arrive on the data stream before close.
	marker := "FINAL-FLUSH-MARKER-98765"
	fs.WriteOutput(t1, []byte(marker))
	fs.ExitTerminal(t1, 0, "")
	var tailBuf bytes.Buffer
	select {
	case <-dsDone:
	case <-time.After(3 * time.Second):
		t.Fatal("data stream did not close after terminal exit")
	}
	for {
		select {
		case msg := <-gotPaint:
			tailBuf.Write(msg)
		default:
			goto drained
		}
	}
drained:
	if !bytes.Contains(tailBuf.Bytes(), []byte(marker)) {
		t.Fatalf("observer truncated final output before exit; got %q", tailBuf.String())
	}

	// 3. Monotonic revision across deterministic session destroy + recreate.
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	revBeforeRecreate := b.nextRev
	fs.AddTerminal(hc.Terminal{
		Address: "t1b",
		ID:      "t1b",
		CWD:     "/tmp/proj-clear",
		State:   "live",
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var recreatedView rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": sid1}, &recreatedView); err != nil {
		t.Fatalf("recreated deterministic session view: %v", err)
	}
	if recreatedView.Revision <= revBeforeRecreate {
		t.Fatalf("recreated session revision regressed: got %d, want > %d", recreatedView.Revision, revBeforeRecreate)
	}

	// 4. Reserved prefix label "dir:trick" in session.create must not 404 or hijack dir:trick.
	var dirTrick struct {
		SessionID string `json:"session_id"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{"label": "dir:trick"}, &dirTrick); err != nil {
		t.Fatalf("session.create dir:trick: %v", err)
	}
	var trickView rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": dirTrick.SessionID}, &trickView); err != nil {
		t.Fatalf("session.view dir:trick (must not 404): %v", err)
	}
	if trickView.Label != "dir:trick" {
		t.Fatalf("dir:trick label = %q, want %q", trickView.Label, "dir:trick")
	}

	// 5. Concurrent unnamed session.create calls must produce distinct session IDs.
	var wg sync.WaitGroup
	concIDs := make([]string, 2)
	concErrs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var r struct {
				SessionID string `json:"session_id"`
			}
			concErrs[idx] = c.Call(t.Context(), "session.create", map[string]any{}, &r)
			concIDs[idx] = r.SessionID
		}(i)
	}
	wg.Wait()
	for i, cerr := range concErrs {
		if cerr != nil {
			t.Fatalf("concurrent session.create[%d]: %v", i, cerr)
		}
	}
	if concIDs[0] == "" || concIDs[1] == "" || concIDs[0] == concIDs[1] {
		t.Fatalf("concurrent session.create collided: %v", concIDs)
	}

	// 6. Cross-window session.move_block on a parent must leave its unlabeled hc child in source window.
	pAddr := fs.AddTerminal(hc.Terminal{
		Address: "tp",
		ID:      "tp",
		CWD:     "/tmp/lineage-test",
		State:   "live",
	})
	cAddr := fs.AddTerminal(hc.Terminal{
		Address: "tc",
		ID:      "tc",
		Parent:  "tp",
		CWD:     "/tmp/lineage-test",
		State:   "live",
	})
	dAddr := fs.AddTerminal(hc.Terminal{
		Address: "td",
		ID:      "td",
		CWD:     "/tmp/lineage-test",
		State:   "live",
	})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w = b.snapshot()
	linSID := b.IDs.Rex("session", w.SessOf[pAddr])
	pBID := b.IDs.Rex("block", pAddr)
	dBID := b.IDs.Rex("block", dAddr)
	srcWinBefore := w.WinOf[pAddr]
	dstWinBefore := w.WinOf[dAddr]
	if err := c.Call(t.Context(), "session.move_block", map[string]any{
		"session_id":      linSID,
		"block_id":        pBID,
		"anchor_block_id": dBID,
		"direction":       "horizontal",
		"side":            "after",
	}, nil); err != nil {
		t.Fatalf("move parent across windows: %v", err)
	}
	w = b.snapshot()
	if w.WinOf[pAddr] != dstWinBefore {
		t.Fatalf("parent window = %q, want %q", w.WinOf[pAddr], dstWinBefore)
	}
	if w.WinOf[cAddr] != srcWinBefore {
		t.Fatalf("unlabeled child was dragged to %q instead of staying in %q", w.WinOf[cAddr], srcWinBefore)
	}

	// 7. target.resolve single-session empty block/window query, block->session, uppercase UUID,
	// app client filter, and focus_history.reverse 404 on destroyed session.
	fs2, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs2.Close()
	a1 := fs2.AddTerminal(hc.Terminal{Address: "a1", ID: "a1", CWD: "/tmp/sole", State: "live"})
	a2 := fs2.AddTerminal(hc.Terminal{Address: "a2", ID: "a2", Parent: "a1", CWD: "/tmp/sole", State: "live"})
	cl2 := hc.NewSocketClient(fs2.Socket())
	defer cl2.Close()
	b2 := New(cl2, fs2.CoreID(), "")
	b2.PersistDoc = false
	t.Cleanup(b2.Close)
	if err := b2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c2, _ := dialTestBridge(t, b2)
	w2 := b2.snapshot()
	soleSID := b2.IDs.Rex("session", w2.SessOf[a1])
	soleBID2 := b2.IDs.Rex("block", a2)

	var rBlock struct {
		Results []struct {
			Status string         `json:"status"`
			Target map[string]any `json:"target"`
		} `json:"results"`
	}
	if err := c2.Call(t.Context(), "target.resolve", map[string]any{
		"kinds":   []string{"block"},
		"queries": []string{""},
	}, &rBlock); err != nil {
		t.Fatal(err)
	}
	if len(rBlock.Results) != 1 || rBlock.Results[0].Status != "resolved" {
		t.Fatalf("single-session empty block resolve = %+v, want resolved", rBlock.Results)
	}

	// block:<UPPER-UUID> resolves to owning session when kinds=["session"].
	var rSess struct {
		Results []struct {
			Status string         `json:"status"`
			Target map[string]any `json:"target"`
		} `json:"results"`
	}
	if err := c2.Call(t.Context(), "target.resolve", map[string]any{
		"kinds":   []string{"session"},
		"queries": []string{strings.ToUpper(soleBID2)},
	}, &rSess); err != nil {
		t.Fatal(err)
	}
	if len(rSess.Results) != 1 || rSess.Results[0].Status != "resolved" || rSess.Results[0].Target["session_id"] != soleSID {
		t.Fatalf("block:<UPPER-UUID> -> session resolve = %+v, want %s", rSess.Results, soleSID)
	}

	// Empty client query excludes "cli" clients and returns not_found when no "app" client is connected.
	var rCli struct {
		Results []struct {
			Status string `json:"status"`
		} `json:"results"`
	}
	if err := c2.Call(t.Context(), "target.resolve", map[string]any{
		"kinds":   []string{"client"},
		"queries": []string{""},
	}, &rCli); err != nil {
		t.Fatal(err)
	}
	if len(rCli.Results) != 1 || rCli.Results[0].Status != "not_found" {
		t.Fatalf("empty client resolve with only cli client = %+v, want not_found", rCli.Results)
	}

	// Destroy sole session -> focus_history.reverse must return 404 session_not_found.
	if err := c2.Call(t.Context(), "session.destroy", map[string]any{"session_id": soleSID}, nil); err != nil {
		t.Fatal(err)
	}
	var re *rex.Error
	err = c2.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": soleSID}, nil)
	if !errors.As(err, &re) || re.Status != 404 {
		t.Fatalf("focus_history.reverse on destroyed session: err=%v, want 404", err)
	}
}
