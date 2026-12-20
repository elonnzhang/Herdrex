package hc

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

func TestRexHostIdentityAcrossRestarts(t *testing.T) {
	type identity struct {
		Host     string `json:"host_id"`
		Instance string `json:"instance_id"`
	}
	read := func(coreID, scope string) identity {
		t.Helper()
		fs, err := hcctl.NewFakeServer(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fs.Close() })
		b := New(hcctl.NewSocketClient(fs.Socket()), coreID, scope)
		t.Cleanup(b.Close)
		c, _ := dialTestBackend(t, b)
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
		if status.Tailscale.State != "disabled" || status.Config.Generation != 1 || keymap.Config.Generation != 1 || strings.Contains(status.StartedAt, ".") {
			t.Fatalf("unexpected Rex.app status schema: status=%+v keymap=%+v", status, keymap)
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
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	b := New(hcctl.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer b.Close()
	c, url := dialTestBackend(t, b)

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
}

func TestRexMultiWindowCreateOptionsSplitAndKeepLast(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	b := New(hcctl.NewSocketClient(fs.Socket()), fs.CoreID(), "")
	defer b.Close()
	c, _ := dialTestBackend(t, b)

	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
			Revision int64    `json:"revision"`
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
									"size":          map[string]any{"columns": 132, "rows": 43, "cell_width_px": 10, "cell_height_px": 20},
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
	var sz struct {
		Columns      int    `json:"columns"`
		Rows         int    `json:"rows"`
		CellWidthPx  int    `json:"cell_width_px"`
		CellHeightPx int    `json:"cell_height_px"`
		Owner        string `json:"owner"`
	}
	if err := c.Call(t.Context(), "block.method", map[string]any{
		"session_id": created.SessionID, "block_id": b0, "method": "size",
	}, &sz); err != nil {
		t.Fatalf("size on created block: %v", err)
	}
	if sz.Columns != 132 || sz.Rows != 43 || sz.CellWidthPx != 10 || sz.CellHeightPx != 20 || sz.Owner != c.Welcome.Client.ID {
		t.Fatalf("options.size via WantSize+ClaimCreated = %+v, want 132x43 (10x20) owned by %s", sz, c.Welcome.Client.ID)
	}
	addr0, err := b.hcID(b0, "block")
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := fs.TerminalSnapshot(addr0)
	if !ok || snap.CWD != "/tmp/a" || !slices.Equal(snap.Argv, []string{"sh", "-c", "echo hi"}) {
		t.Fatalf("snap0 = %+v, ok=%v", snap, ok)
	}
	if !hcctl.DrainUntil(2*time.Second, func() bool { return strings.Contains(string(fs.Input(addr0)), "hello\n") }) {
		t.Fatalf("initial_input did not reach hc: %q", string(fs.Input(addr0)))
	}

	// split: anchor returns not_supported.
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

	// 1-block session with keep_last: true returns 409 conflict.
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

	if seq := string(encodeRexKey(backend.P{"key": "tab", "mods": "shift", "text": "\t"})); seq != "\x1b[Z" {
		t.Fatalf("Shift+Tab = %q, want \\x1b[Z", seq)
	}

	if seq := string(encodeMouseEvent(backend.P{"action": "press", "button": "left", "x": 4.0, "y": 2.0})); seq != "\x1b[<0;5;3M" {
		t.Fatalf("mouse press = %q", seq)
	}
	if seq := string(encodeMouseEvent(backend.P{"action": "motion", "buttons": map[string]any{"right": true}, "x": 1.0, "y": 1.0})); seq != "\x1b[<34;2;2M" {
		t.Fatalf("mouse motion drag = %q", seq)
	}
	if seq := string(encodeMouseEvent(backend.P{"action": "motion", "x": 1.0, "y": 1.0})); seq != "\x1b[<35;2;2M" {
		t.Fatalf("mouse motion hover = %q", seq)
	}

	if seq, err := encodeWheelEvent(backend.P{"x": 3.0, "y": 10.0, "delta_x": 0.0, "delta_y": 0.0}); err != nil || len(seq) != 0 {
		t.Fatalf("wheel zero delta = (%q, %v), want empty", seq, err)
	}
	if seq, err := encodeWheelEvent(backend.P{"x": 2.0, "y": 4.0, "delta_y": -1.0, "delta_mode": "line"}); err != nil || string(seq) != "\x1b[<64;3;5M" {
		t.Fatalf("wheel up = (%q, %v)", seq, err)
	}
	if _, err := encodeWheelEvent(backend.P{"delta_y": 1.0, "delta_mode": "furlong"}); err == nil {
		t.Fatal("expected unknown delta_mode error")
	}
}

func TestHardenedLayoutOpsHistoryAndTargets(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	t.Cleanup(b.Close)

	tTab := fs.AddTerminal(hcctl.Terminal{CWD: "/tmp/tabproj", Labels: map[string]string{"herdr.space": "sp1", "herdr.tab": "tab1"}})
	tWild := fs.AddTerminal(hcctl.Terminal{CWD: "/tmp/wildproj"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c, _ := dialTestBackend(t, b)

	w := b.snapshot()
	tabSK := w.SessOf[tTab]
	tabSID := b.IDs.Rex("session", tabSK)
	tabBID := b.IDs.Rex("block", tTab)

	// 1. Floating the sole tiled block fails with 409 conflict.
	var re *rex.Error
	err = c.Call(t.Context(), "session.float_block", map[string]any{"session_id": tabSID, "block_id": tabBID, "bounds": []float64{0.1, 0.1, 0.4, 0.4}}, nil)
	if !errors.As(err, &re) || re.Status != 409 {
		t.Fatalf("float sole tiled block: err=%v, want 409", err)
	}

	// 2. Splitting a herdr.tab window preserves herdr.tab.
	var splitRes struct {
		BlockIDs []string `json:"block_ids"`
		SplitIDs []string `json:"split_ids"`
	}
	if err := c.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": tabSID, "anchor_id": tabBID, "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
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

	// 3. Float second block, close last tiled -> float auto-docks.
	secondBID := splitRes.BlockIDs[0]
	if err := c.Call(t.Context(), "session.float_block", map[string]any{"session_id": tabSID, "block_id": secondBID, "bounds": []float64{0.1, 0.1, 0.4, 0.4}}, nil); err != nil {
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

	// 4. focus_history.reverse omits cursor when reversed=false.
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

	// 6. Common.ClientUndoClose returns 404 not_found ("nothing to undo").
	err = c.Call(t.Context(), "client.undo_close", map[string]any{}, nil)
	if !errors.As(err, &re) || re.Status != 404 {
		t.Fatalf("undo_close: err=%v, want 404", err)
	}

	// 7. target.complete emits ordinal and 6-hex id completions.
	var comp struct {
		Completions []struct {
			Form  string `json:"form"`
			Value string `json:"value"`
		} `json:"completions"`
	}
	if err := c.Call(t.Context(), "target.complete", map[string]any{
		"kinds":  []string{"window"},
		"prefix": "",
		"scope":  map[string]any{"session": wildSID},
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
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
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

	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	b.home = homeDir
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := dialTestBackend(t, b)

	// 1. Unnamed local create with no cwd starts in $HOME and names session "~".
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
		t.Fatalf("unnamed local session CWD = %q (ok=%v), want $HOME %q", snap.CWD, ok, homeDir)
	}
	var v1 rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": r1.SessionID}, &v1); err != nil {
		t.Fatal(err)
	}
	if v1.Label != "~" {
		t.Fatalf("first unnamed session label = %q, want %q", v1.Label, "~")
	}

	// 2. Second unnamed local create gets "~-2".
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

	// 3. Unnamed create with explicit options.cwd inside Git repo uses repo name.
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

	// 4. Remote scoped backend leaves cwd empty for hc to pick remote home.
	fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	fs.DefaultCWD = "/home/ubuntu/work"
	bGPU := New(client, fs.CoreID(), "gpu")
	bGPU.home = homeDir
	t.Cleanup(bGPU.Close)
	if err := bGPU.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	cGPU, _ := dialTestBackend(t, bGPU)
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
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	t1 := fs.AddTerminal(hcctl.Terminal{
		Address: "t1", ID: "t1", CWD: "/tmp/proj-clear", State: "live",
	})
	fs.WriteOutput(t1, []byte("\x1b[?2004hready$ "))

	client := hcctl.NewSocketClient(fs.Socket())
	defer client.Close()
	b := New(client, fs.CoreID(), "")
	b.PersistDoc = false
	t.Cleanup(b.Close)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c, _ := dialTestBackend(t, b)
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

	// Cold-hub paste waits for initial paint and wraps in bracketed paste markers.
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": sid1, "block_id": bid1,
		"event": map[string]any{"type": "paste", "payload": map[string]any{"text": "line1\nline2"}},
	}, nil); err != nil {
		t.Fatalf("cold-hub paste: %v", err)
	}
	waitInputContains(t1, 0, "\x1b[200~line1\nline2\x1b[201~")

	// Open Rex data stream and verify clear/reset broadcast to viewer without PTY stdin,
	// preserving DECSET 2004 bracketed paste after reset.
	if err := c.Call(t.Context(), "session.attach", map[string]any{"session_id": sid1}, nil); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Terminal(t.Context(), sid1, bid1)
	if err != nil {
		t.Fatalf("c.Terminal: %v", err)
	}
	defer ds.Close()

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
	if err := c.Call(t.Context(), "block.method", map[string]any{"session_id": sid1, "block_id": bid1, "method": "clear"}, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := c.Call(t.Context(), "block.method", map[string]any{"session_id": sid1, "block_id": bid1, "method": "reset"}, nil); err != nil {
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
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": sid1, "block_id": bid1,
		"event": map[string]any{"type": "paste", "payload": map[string]any{"text": "after-reset"}},
	}, nil); err != nil {
		t.Fatalf("paste after reset: %v", err)
	}
	waitInputContains(t1, inputBefore, "\x1b[200~after-reset\x1b[201~")

	// 2. Fast-exit observer output drain.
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
	fs.AddTerminal(hcctl.Terminal{Address: "t1b", ID: "t1b", CWD: "/tmp/proj-clear", State: "live"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	var recreatedView rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": sid1}, &recreatedView); err != nil {
		t.Fatalf("recreated deterministic session view: %v", err)
	}
	if int64(recreatedView.Revision) <= revBeforeRecreate {
		t.Fatalf("recreated session revision regressed: got %d, want > %d", recreatedView.Revision, revBeforeRecreate)
	}

	// 4. Reserved prefix label "dir:trick" in session.create.
	var dirTrick struct {
		SessionID string `json:"session_id"`
	}
	if err := c.Call(t.Context(), "session.create", map[string]any{"label": "dir:trick"}, &dirTrick); err != nil {
		t.Fatalf("session.create dir:trick: %v", err)
	}
	var trickView rex.View
	if err := c.Call(t.Context(), "session.view", map[string]any{"session_id": dirTrick.SessionID}, &trickView); err != nil {
		t.Fatalf("session.view dir:trick: %v", err)
	}
	if trickView.Label != "dir:trick" {
		t.Fatalf("dir:trick label = %q, want %q", trickView.Label, "dir:trick")
	}

	// 5. Concurrent unnamed session.create calls produce distinct session IDs.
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

	// 6. Cross-window session.move_block on parent leaves unlabeled hc child in source window.
	pAddr := fs.AddTerminal(hcctl.Terminal{Address: "tp", ID: "tp", CWD: "/tmp/lineage-test", State: "live"})
	cAddr := fs.AddTerminal(hcctl.Terminal{Address: "tc", ID: "tc", Parent: "tp", CWD: "/tmp/lineage-test", State: "live"})
	dAddr := fs.AddTerminal(hcctl.Terminal{Address: "td", ID: "td", CWD: "/tmp/lineage-test", State: "live"})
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
		"session_id": linSID, "block_id": pBID, "anchor_block_id": dBID,
		"direction": "horizontal", "side": "after",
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

	// 7. target.resolve checks + Common focus_history.reverse on unattached/destroyed session.
	fs2, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs2.Close()
	a1 := fs2.AddTerminal(hcctl.Terminal{Address: "a1", ID: "a1", CWD: "/tmp/sole", State: "live"})
	a2 := fs2.AddTerminal(hcctl.Terminal{Address: "a2", ID: "a2", Parent: "a1", CWD: "/tmp/sole", State: "live"})
	cl2 := hcctl.NewSocketClient(fs2.Socket())
	defer cl2.Close()
	b2 := New(cl2, fs2.CoreID(), "")
	b2.PersistDoc = false
	t.Cleanup(b2.Close)
	if err := b2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c2, _ := dialTestBackend(t, b2)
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
		"kinds": []string{"block"}, "queries": []string{""},
	}, &rBlock); err != nil {
		t.Fatal(err)
	}
	if len(rBlock.Results) != 1 || rBlock.Results[0].Status != "resolved" {
		t.Fatalf("single-session empty block resolve = %+v, want resolved", rBlock.Results)
	}

	var rSess struct {
		Results []struct {
			Status string         `json:"status"`
			Target map[string]any `json:"target"`
		} `json:"results"`
	}
	if err := c2.Call(t.Context(), "target.resolve", map[string]any{
		"kinds": []string{"session"}, "queries": []string{strings.ToUpper(soleBID2)},
	}, &rSess); err != nil {
		t.Fatal(err)
	}
	if len(rSess.Results) != 1 || rSess.Results[0].Status != "resolved" || rSess.Results[0].Target["session_id"] != soleSID {
		t.Fatalf("block:<UPPER-UUID> -> session resolve = %+v, want %s", rSess.Results, soleSID)
	}

	var rCli struct {
		Results []struct {
			Status string `json:"status"`
		} `json:"results"`
	}
	if err := c2.Call(t.Context(), "target.resolve", map[string]any{
		"kinds": []string{"client"}, "queries": []string{""},
	}, &rCli); err != nil {
		t.Fatal(err)
	}
	if len(rCli.Results) != 1 || rCli.Results[0].Status != "not_found" {
		t.Fatalf("empty client resolve with only cli client = %+v, want not_found", rCli.Results)
	}

	if err := c2.Call(t.Context(), "session.destroy", map[string]any{"session_id": soleSID}, nil); err != nil {
		t.Fatal(err)
	}
	var re *rex.Error
	err = c2.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": soleSID}, nil)
	if !errors.As(err, &re) || re.Status != 409 {
		t.Fatalf("focus_history.reverse on unattached/destroyed session: err=%v, want 409 from Common", err)
	}
}

func TestPreMergeHCRegressions(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	ctx := t.Context()

	t1 := fs.AddTerminal(hcctl.Terminal{Name: "a", CWD: t.TempDir(), Labels: hcctl.Labels{"rex.session": "s1", "rex.window": "w1"}})
	t2 := fs.AddTerminal(hcctl.Terminal{Name: "b", CWD: t.TempDir(), Labels: hcctl.Labels{"rex.session": "s1", "rex.window": "w1"}})
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. labelAll succeeds if at least one terminal was labeled and another had already exited (not_found).
	fs.ExitTerminal(t2, 0, "")
	if err := b.labelAll(ctx, []string{t1, "nonexistent-addr"}, "rex.window_label=renamed"); err != nil {
		t.Fatalf("labelAll with one missing terminal: %v", err)
	}

	// 2. SessionBootstrap accepts both preferred_session_id and attach_session_ids without 400.
	_ = ts
	c, _ := dialTestBackend(t, b)
	sid := b.IDs.Rex("session", "\x00s:s1")
	var boot backend.SessionBootstrapResult
	if err := c.Call(ctx, "session.bootstrap", map[string]any{
		"event_scope":          "all",
		"preferred_session_id": sid,
		"attach_session_ids":   []string{sid},
	}, &boot); err != nil {
		t.Fatalf("session.bootstrap with both preferred_session_id and attach_session_ids: %v", err)
	}
	if len(boot.AttachedSessions) != 1 || boot.AttachedSessions[0].Session.SessionID != sid {
		t.Fatalf("bootstrap attached_sessions = %+v", boot.AttachedSessions)
	}

	// 3. Remote machine path_prepend never leaks the local machine's $PATH.
	t.Setenv("PATH", "/local-only-secret-dir")
	spec := b.leafSpawnSpec(ctx, backend.P{
		"block": map[string]any{
			"flavor":  rex.ShellFlavor,
			"options": map[string]any{"path_prepend": []any{"/custom/bin"}},
		},
	}, "", "remote-box")
	if strings.Contains(spec.env["PATH"], "/local-only-secret-dir") {
		t.Fatalf("remote machine PATH leaked local PATH: %q", spec.env["PATH"])
	}
	if !strings.HasPrefix(spec.env["PATH"], "/custom/bin:") {
		t.Fatalf("remote machine PATH = %q, want /custom/bin: prefix", spec.env["PATH"])
	}
}

// A remote terminal's foreground process has no user Herdrex can see: Rex
// reports user_id 0 for it, never null, and terminal.process gives no home,
// since the home this machine has is not the remote one.
func TestRemoteProcessUserAndHome(t *testing.T) {
	fs, err := hcctl.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	client := hcctl.NewSocketClient(fs.Socket())
	t.Cleanup(func() { _ = client.Close() })
	b := New(client, fs.CoreID(), "")
	b.PersistDoc = false
	t.Cleanup(b.Close)
	fs.AddMachine(hcctl.Machine{Name: "gpu", Connected: true})
	addr := fs.AddTerminal(hcctl.Terminal{
		Address: "gpu/t9", ID: "t9", Host: "gpu", CWD: "/srv", State: "live", PID: 42,
		Foreground: &hcctl.Foreground{PID: 42, Name: "sh"},
	})
	b.SetHome("/Users/local-only")
	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	block := b.IDs.Rex("block", addr)
	if sid == "" {
		t.Fatalf("no session for %s", addr)
	}
	c, _ := dialTestBackend(t, b)
	if err := c.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	var proc map[string]any
	if err := c.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": block, "method": "process"}, &proc); err != nil {
		t.Fatalf("process: %v", err)
	}
	if h, ok := proc["home"]; ok && h != nil {
		t.Fatalf("process.home = %v for a remote terminal, want none", h)
	}

	fs.UpdateTerminal(addr, func(x *hcctl.Terminal) { x.Foreground = &hcctl.Foreground{PID: 77, Name: "vim"} })
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-c.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if json.Unmarshal(ev.Payload, &se) != nil || se.Event.Type != "block_event" {
				continue
			}
			var be rex.BlockEvent
			if json.Unmarshal(se.Event.Payload, &be) != nil || be.Name != "process_changed" {
				continue
			}
			var p struct {
				Foreground map[string]json.RawMessage `json:"foreground"`
			}
			if err := json.Unmarshal(be.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if got := string(p.Foreground["user_id"]); got != "0" {
				t.Fatalf("process_changed.foreground.user_id = %s, want 0", got)
			}
			return
		case <-deadline:
			t.Fatal("no process_changed event")
		}
	}
}

func TestMarkedPath(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{"\nherdrex-path:/usr/bin:/bin\n", "/usr/bin:/bin"},
		{"Welcome to gpu!\r\nlast login: today\n\nherdrex-path:/opt/bin:/usr/bin\n", "/opt/bin:/usr/bin"},
		{"/usr/bin:/bin", ""},
		{"\nherdrex-path:\n", ""},
	} {
		if got := markedPath([]byte(tc.out)); got != tc.want {
			t.Errorf("markedPath(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}
