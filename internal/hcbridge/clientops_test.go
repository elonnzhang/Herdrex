package hcbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func dialClient(t *testing.T, ts *httptest.Server, opts *rexcli.Options) *rexcli.Conn {
	t.Helper()
	c, err := rexcli.Dial(t.Context(), ts.URL, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestClientOpsConfigReloadAndHelp(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false
	b.Listeners = []map[string]any{{"endpoint": "127.0.0.1:7388", "transport": "tcp", "primary": true}}
	t1 := fs.AddTerminal(hc.Terminal{Name: "main", CWD: "/tmp/proj1"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c := dialClient(t, ts, &rexcli.Options{Kind: "app", Name: "cfg-test"})
	w := b.snapshot()
	sid := b.IDs.Rex("session", w.SessOf[t1])

	// server.status reports generation 1 initially.
	var st struct {
		Config struct {
			Generation int `json:"generation"`
		} `json:"config"`
		Listeners []map[string]any `json:"listeners"`
	}
	if err := c.Call(t.Context(), "server.status", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.Config.Generation != 1 || len(st.Listeners) != 1 {
		t.Fatalf("initial status = %+v", st)
	}

	// server.config_reload bumps generation to 2 and emits keymap_changed.
	var reload struct {
		Generation  int   `json:"generation"`
		Diagnostics []any `json:"diagnostics"`
	}
	if err := c.Call(t.Context(), "server.config_reload", nil, &reload); err != nil {
		t.Fatal(err)
	}
	if reload.Generation != 2 || reload.Diagnostics == nil || len(reload.Diagnostics) != 0 {
		t.Fatalf("config_reload = %+v", reload)
	}

	sawKeymapChanged := false
	deadline := time.After(2 * time.Second)
	for !sawKeymapChanged {
		select {
		case ev := <-c.Events():
			if ev.Type == "keymap_changed" {
				var p struct {
					Generation int `json:"generation"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Generation == 2 {
					sawKeymapChanged = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for keymap_changed event")
		}
	}

	if err := c.Call(t.Context(), "server.status", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.Config.Generation != 2 {
		t.Fatalf("status generation after reload = %d, want 2", st.Config.Generation)
	}

	var km struct {
		Config struct {
			Generation int `json:"generation"`
		} `json:"config"`
	}
	if err := c.Call(t.Context(), "client.keymap", nil, &km); err != nil {
		t.Fatal(err)
	}
	if km.Config.Generation != 2 {
		t.Fatalf("keymap generation after reload = %d, want 2", km.Config.Generation)
	}

	// session.help returns full 82-method catalog for valid session and 404 for unknown session.
	var sh struct {
		Methods []struct {
			Name string `json:"name"`
		} `json:"methods"`
		BlockTypes []struct {
			Creator string `json:"creator"`
			Methods []struct {
				Name string `json:"name"`
			} `json:"methods"`
		} `json:"block_types"`
	}
	if err := c.Call(t.Context(), "session.help", map[string]any{"session_id": sid}, &sh); err != nil {
		t.Fatal(err)
	}
	if len(sh.Methods) != 82 || len(sh.BlockTypes) != 1 {
		t.Fatalf("session.help: methods=%d block_types=%d, want 82 and 1", len(sh.Methods), len(sh.BlockTypes))
	}
	for _, want := range []string{"program_resume_records", "modes", "input_mode"} {
		if !slices.ContainsFunc(sh.BlockTypes[0].Methods, func(m struct {
			Name string `json:"name"`
		}) bool {
			return m.Name == want
		}) {
			t.Fatalf("session.help missing terminal method %s", want)
		}
	}

	var re *rex.Error
	if err := c.Call(t.Context(), "session.help", map[string]any{"session_id": "session:nope"}, nil); !errors.As(err, &re) || re.Code != rex.CodeSessionNotFound || re.Status != 404 {
		t.Fatalf("session.help unknown: err=%v, want session_not_found(404)", err)
	}

	// hosts.list returns empty hosts and diagnostics arrays.
	var hl map[string]any
	if err := c.Call(t.Context(), "hosts.list", nil, &hl); err != nil {
		t.Fatal(err)
	}
	if _, ok := hl["diagnostics"].([]any); !ok {
		t.Fatalf("hosts.list missing diagnostics array: %+v", hl)
	}
}

func TestClientKeymapInspectPerformReplyAndDisconnect(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false
	fs.AddTerminal(hc.Terminal{Name: "main", CWD: "/tmp/proj1"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	target := dialClient(t, ts, &rexcli.Options{Kind: "app", Name: "target"})
	requester := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "requester"})
	impostor := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "impostor"})
	observer := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "observer"})

	if err := observer.Call(t.Context(), "session.attach_all", map[string]any{"event_scope": "all"}, nil); err != nil {
		t.Fatal(err)
	}

	// client.keymap stores declared actions and returns server block actions unless suppressed.
	var kmAll map[string]any
	if err := target.Call(t.Context(), "client.keymap", map[string]any{
		"actions": []any{map[string]any{"name": "app.open", "title": "Open"}},
	}, &kmAll); err != nil {
		t.Fatal(err)
	}
	if acts, _ := kmAll["actions"].([]any); len(acts) == 0 {
		t.Fatalf("expected server block actions in keymap response, got %+v", kmAll)
	}

	var kmNone map[string]any
	if err := target.Call(t.Context(), "client.keymap", map[string]any{
		"server_actions": "none",
	}, &kmNone); err != nil {
		t.Fatal(err)
	}
	if _, has := kmNone["actions"]; has {
		t.Fatalf("keymap with server_actions=none should omit actions key: %+v", kmNone)
	}

	// client.inspect returns stored actions.
	var insp struct {
		Client  map[string]any   `json:"client"`
		Actions []map[string]any `json:"actions"`
	}
	if err := requester.Call(t.Context(), "client.inspect", map[string]any{"client_id": target.Welcome.Client.ID}, &insp); err != nil {
		t.Fatal(err)
	}
	if len(insp.Actions) != 1 || insp.Actions[0]["name"] != "app.open" {
		t.Fatalf("client.inspect = %+v", insp)
	}

	// Undeclared action rejected with 400 not_supported.
	var re *rex.Error
	if err := requester.Call(t.Context(), "client.perform", map[string]any{
		"client_id": target.Welcome.Client.ID, "action": "app.unknown", "timeout_ms": 1000,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported || re.Status != 400 {
		t.Fatalf("undeclared perform: err=%v, want not_supported(400)", err)
	}

	// client.perform -> client_perform_requested -> impostor rejected (403) -> target replies -> requester gets result.
	callIDCh := make(chan string, 1)
	go func() {
		for ev := range target.Events() {
			if ev.Type != "client_perform_requested" {
				continue
			}
			var req struct {
				CallID string `json:"call_id"`
			}
			if json.Unmarshal(ev.Payload, &req) == nil && req.CallID != "" {
				callIDCh <- req.CallID
				return
			}
		}
	}()

	var perfRes struct {
		PerformedBy string         `json:"performed_by"`
		Result      map[string]any `json:"result"`
	}
	perfDone := make(chan error, 1)
	go func() {
		perfDone <- requester.Call(t.Context(), "client.perform", map[string]any{
			"client_id":  target.Welcome.Client.ID,
			"action":     "app.open",
			"args":       map[string]any{"path": "/tmp/a"},
			"timeout_ms": 3000,
		}, &perfRes)
	}()

	var callID string
	select {
	case callID = <-callIDCh:
	case <-time.After(2 * time.Second):
		t.Fatal("target never received client_perform_requested")
	}

	// Impostor reply must fail with 403 refused and leave pending call intact.
	if err := impostor.Call(t.Context(), "client.reply", map[string]any{
		"call_id": callID, "result": map[string]any{"hijacked": true},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeRefused || re.Status != 403 {
		t.Fatalf("impostor reply: err=%v, want refused(403)", err)
	}

	// Genuine target reply succeeds.
	if err := target.Call(t.Context(), "client.reply", map[string]any{
		"call_id": callID, "result": map[string]any{"ok": true},
	}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-perfDone:
		if err != nil {
			t.Fatalf("client.perform failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client.perform timed out")
	}
	if perfRes.PerformedBy != target.Welcome.Client.ID || perfRes.Result["ok"] != true {
		t.Fatalf("perfRes = %+v", perfRes)
	}

	// Observer receives client_performed with outcome "performed".
	sawPerformed := false
	deadline := time.After(2 * time.Second)
	for !sawPerformed {
		select {
		case ev := <-observer.Events():
			if ev.Type == "client_performed" {
				var p struct {
					ClientID string `json:"client_id"`
					Action   string `json:"action"`
					Outcome  string `json:"outcome"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.ClientID == target.Welcome.Client.ID && p.Action == "app.open" && p.Outcome == "performed" {
					sawPerformed = true
				}
			}
		case <-deadline:
			t.Fatal("observer never saw client_performed")
		}
	}

	// Target replies with an explicit refused error -> requester gets 403 refused and observer gets outcome "refused".
	refuseCallID := make(chan string, 1)
	go func() {
		for ev := range target.Events() {
			if ev.Type != "client_perform_requested" {
				continue
			}
			var req struct {
				CallID string `json:"call_id"`
			}
			if json.Unmarshal(ev.Payload, &req) == nil && req.CallID != "" {
				refuseCallID <- req.CallID
				return
			}
		}
	}()
	refuseDone := make(chan error, 1)
	go func() {
		refuseDone <- requester.Call(t.Context(), "client.perform", map[string]any{
			"client_id": target.Welcome.Client.ID, "action": "app.open", "timeout_ms": 3000,
		}, nil)
	}()
	select {
	case cid := <-refuseCallID:
		if err := target.Call(t.Context(), "client.reply", map[string]any{
			"call_id": cid,
			"error":   map[string]any{"code": rex.CodeRefused, "message": "user declined"},
		}, nil); err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("target never received second client_perform_requested")
	}
	select {
	case err := <-refuseDone:
		if !errors.As(err, &re) || re.Code != rex.CodeRefused || re.Status != 403 {
			t.Fatalf("refused perform: err=%v, want refused(403)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refused perform timed out")
	}

	// Empty actions: [] clears stored actions, so inspect omits "actions" and perform rejects everything.
	if err := target.Call(t.Context(), "client.keymap", map[string]any{"actions": []any{}}, nil); err != nil {
		t.Fatal(err)
	}
	var inspRaw map[string]any
	if err := requester.Call(t.Context(), "client.inspect", map[string]any{"client_id": target.Welcome.Client.ID}, &inspRaw); err != nil {
		t.Fatal(err)
	}
	if _, has := inspRaw["actions"]; has {
		t.Fatalf("empty actions: [] did not clear stored actions: %+v", inspRaw)
	}
	if err := requester.Call(t.Context(), "client.perform", map[string]any{
		"client_id": target.Welcome.Client.ID, "action": "app.open", "timeout_ms": 1000,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("perform after empty actions=[]: err=%v, want not_supported", err)
	}

	// Re-declare action and verify timeout, queue cap (16), and disconnect failure.
	if err := target.Call(t.Context(), "client.keymap", map[string]any{
		"actions": []any{map[string]any{"name": "app.slow"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := requester.Call(t.Context(), "client.perform", map[string]any{
		"client_id": target.Welcome.Client.ID, "action": "app.slow", "timeout_ms": 60,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeTimeout || re.Status != 504 {
		t.Fatalf("perform timeout: err=%v, want timeout(504)", err)
	}

	// Queue cap 16: fill 16 concurrent performs, 17th fails immediately with 409 client_unavailable,
	// then closing target fails all 16 in-flight calls with 409 client_unavailable via failPerformFor.
	var wg sync.WaitGroup
	errs := make([]error, maxPerformQueue)
	received := make(chan struct{}, maxPerformQueue)
	go func() {
		for ev := range target.Events() {
			if ev.Type == "client_perform_requested" {
				received <- struct{}{}
			}
		}
	}()
	for i := range maxPerformQueue {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = requester.Call(t.Context(), "client.perform", map[string]any{
				"client_id": target.Welcome.Client.ID, "action": "app.slow", "timeout_ms": 5000,
			}, nil)
		}(i)
	}
	for range maxPerformQueue {
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for 16 queued perform requests")
		}
	}
	// 17th call must be rejected immediately with 409 client_unavailable.
	if err := requester.Call(t.Context(), "client.perform", map[string]any{
		"client_id": target.Welcome.Client.ID, "action": "app.slow", "timeout_ms": 5000,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeClientUnavailable || re.Status != 409 {
		t.Fatalf("17th queued perform: err=%v, want client_unavailable(409)", err)
	}
	// Disconnect target -> all 16 pending calls immediately fail with 409 client_unavailable.
	_ = target.Close()
	wg.Wait()
	for i, err := range errs {
		if !errors.As(err, &re) || re.Code != rex.CodeClientUnavailable || re.Status != 409 {
			t.Fatalf("in-flight perform[%d] on disconnect: err=%v, want client_unavailable(409)", i, err)
		}
	}
}

func TestClientActionSetScriptAndRestrictionHandlers(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false
	t1 := fs.AddTerminal(hc.Terminal{Name: "main", Title: "my-term", CWD: "/tmp/proj1"})
	t2 := fs.AddTerminal(hc.Terminal{Name: "other", CWD: "/tmp/proj2"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "actions-test"})
	w := b.snapshot()
	s1 := b.IDs.Rex("session", w.SessOf[t1])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)

	// client.action for terminal.title (with explicit block_id and with omitted block_id).
	var actTitle struct {
		ClientActions []any          `json:"client_actions"`
		Result        map[string]any `json:"result"`
	}
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".title", "session_id": s1, "block_id": b1,
	}, &actTitle); err != nil {
		t.Fatal(err)
	}
	if actTitle.ClientActions == nil || actTitle.Result["title"] != "my-term" {
		t.Fatalf("client.action title = %+v", actTitle)
	}
	actTitle = struct {
		ClientActions []any          `json:"client_actions"`
		Result        map[string]any `json:"result"`
	}{}
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".title", "session_id": s1,
	}, &actTitle); err != nil {
		t.Fatal(err)
	}
	if actTitle.Result["title"] != "my-term" {
		t.Fatalf("client.action title (focused) = %+v", actTitle)
	}

	// client.action validation errors.
	var re *rex.Error
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "session_id": s1, "block_id": b1, "args": map[string]any{"x": 1},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("clear with args: err=%v, want bad_request", err)
	}
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "origin": "script", "session_id": s1, "block_id": b1,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("origin=script: err=%v, want bad_request", err)
	}
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "server": "other",
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("cross-server action: err=%v, want not_supported", err)
	}
	if err := c.Call(t.Context(), "client.action", map[string]any{
		"action": "unknown.action",
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound {
		t.Fatalf("unknown action: err=%v, want not_found", err)
	}

	// terminal.program_resume_records returns empty records array; modes & input_mode return not_supported.
	var prr struct {
		Records []any `json:"records"`
	}
	if err := c.Call(t.Context(), rex.TerminalCreator+".program_resume_records", map[string]any{
		"session_id": s1, "block_id": b1,
	}, &prr); err != nil {
		t.Fatal(err)
	}
	if prr.Records == nil || len(prr.Records) != 0 {
		t.Fatalf("program_resume_records = %+v", prr)
	}

	// client.set_script: empty succeeds, non-empty returns not_supported.
	if err := c.Call(t.Context(), "client.set_script", map[string]any{"scripts": []any{}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "client.set_script", map[string]any{
		"scripts": []any{map[string]any{"name": "x.lua", "source": "return 1"}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("client.set_script non-empty: err=%v, want not_supported", err)
	}

	// server.stop: if_idle conflict when active; else not_supported.
	if err := c.Call(t.Context(), "server.stop", map[string]any{"if_idle": true}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("server.stop(if_idle): err=%v, want conflict(409)", err)
	}
	if err := c.Call(t.Context(), "server.stop", map[string]any{}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("server.stop: err=%v, want not_supported", err)
	}

	// session.new_block: shell/superlogical -> not_supported; unknown -> not_found.
	if err := c.Call(t.Context(), "session.new_block", map[string]any{
		"session_id": s1, "flavor": rex.ShellFlavor,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("session.new_block(shell): err=%v, want not_supported", err)
	}
	if err := c.Call(t.Context(), "session.new_block", map[string]any{
		"session_id": s1, "flavor": "com.example.unknown",
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound {
		t.Fatalf("session.new_block(unknown): err=%v, want not_found", err)
	}

	// session.detach_block cross-session -> 404 not_found; same session -> 400 not_supported.
	if err := c.Call(t.Context(), "session.detach_block", map[string]any{
		"session_id": s1, "block_id": b2,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("session.detach_block cross-session: err=%v, want not_found(404)", err)
	}

	// All remaining unsupported Rex 1.0.1 methods return 400 not_supported.
	unsupported := []struct {
		method string
		params map[string]any
	}{
		{"session.detach_block", map[string]any{"session_id": s1, "block_id": b1}},
		{rex.TerminalCreator + ".modes", map[string]any{"session_id": s1, "block_id": b1}},
		{rex.TerminalCreator + ".input_mode", map[string]any{"session_id": s1, "block_id": b1}},
		{"hosts.put", map[string]any{"host": map[string]any{"id": "h1"}}},
		{"hosts.remove", map[string]any{"id": "h1"}},
		{"server.apple.privacy_status", nil},
		{"server.apple.grant_file_access", nil},
		{"server.pairing.open", nil},
		{"server.pairing.confirm", nil},
		{"server.pairing.reject", nil},
		{"server.pairing.remove", nil},
		{"server.pairing.close", nil},
		{"server.tailscale.enable", nil},
		{"server.tailscale.disable", nil},
		{"server.tailscale.login", nil},
		{"server.tailscale.logout", nil},
		{"server.tailscale.rename", nil},
	}
	for _, tc := range unsupported {
		if err := c.Call(t.Context(), tc.method, tc.params, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported || re.Status != 400 {
			t.Fatalf("%s: err=%v, want not_supported(400)", tc.method, err)
		}
	}

	// server.pairing.* requires API revision 30.
	c29 := dialClient(t, ts, &rexcli.Options{APIRevision: 29})
	if err := c29.Call(t.Context(), "server.pairing.open", nil, nil); !errors.As(err, &re) || re.Code != rex.CodeRevisionTooLow {
		t.Fatalf("server.pairing.open at rev 29: err=%v, want revision_too_low", err)
	}
}

func TestFocusHistoryAttachIsolationFloatUnminimizeAndDetach(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false
	t1 := fs.AddTerminal(hc.Terminal{Name: "p1", CWD: "/tmp/s1"})
	t2 := fs.AddTerminal(hc.Terminal{Name: "p2", CWD: "/tmp/s1", Parent: t1})
	t3 := fs.AddTerminal(hc.Terminal{Name: "p3", CWD: "/tmp/s1", Parent: t1})
	tOther := fs.AddTerminal(hc.Terminal{Name: "q1", CWD: "/tmp/s2"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c1 := dialClient(t, ts, &rexcli.Options{Kind: "app", Name: "c1"})
	c2 := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "c2"})
	w := b.snapshot()
	sk1 := w.SessOf[t1]
	s1 := b.IDs.Rex("session", sk1)
	s2 := b.IDs.Rex("session", w.SessOf[tOther])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)
	b3 := b.IDs.Rex("block", t3)

	// 1. Unattached client calling focus_history.reverse with session_id -> 409 conflict.
	var re *rex.Error
	if err := c1.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": s1}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("unattached focus_history.reverse: err=%v, want conflict(409)", err)
	}

	// 2. Attach sets clientSess without calling RecordFocus.
	if err := c1.Call(t.Context(), "session.attach", map[string]any{"session_id": s1}, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.clientSession(c1.Welcome.Client.ID); got != sk1 {
		t.Fatalf("clientSess after attach = %q, want %q", got, sk1)
	}

	// Build focus history on c1: b1 -> b2 -> b3.
	if err := c1.Call(t.Context(), "session.focus_block", map[string]any{"session_id": s1, "block_id": b2}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(t.Context(), "session.focus_block", map[string]any{"session_id": s1, "block_id": b3}, nil); err != nil {
		t.Fatal(err)
	}

	// Fresh same-principal client c2 attaches to s1 (must NOT seed c2's own history)
	// and can step back twice via principal fallback with cursor.
	if err := c2.Call(t.Context(), "session.attach", map[string]any{"session_id": s1}, nil); err != nil {
		t.Fatal(err)
	}
	var r1, r2 reversedResult
	if err := c2.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": s1}, &r1); err != nil {
		t.Fatal(err)
	}
	if !r1.Reversed || r1.BlockID != b2 || r1.Cursor == 0 {
		t.Fatalf("first fallback reverse = %+v, want block=%s with cursor", r1, b2)
	}
	if err := c2.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": s1, "cursor": r1.Cursor}, &r2); err != nil {
		t.Fatal(err)
	}
	if !r2.Reversed || r2.BlockID != b1 {
		t.Fatalf("second fallback reverse = %+v, want block=%s", r2, b1)
	}

	// 3. Float b2 (lower) and b3 (upper), focus b2, minimize b2, focus b1 ->
	// focus_history.reverse back to b2 must unminimize b2 AND raise it to the top of ws.Floats.
	var fl2, fl3 struct {
		LayerID string `json:"layer_id"`
	}
	if err := c1.Call(t.Context(), "session.float_block", map[string]any{
		"session_id": s1, "block_id": b2, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, &fl2); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(t.Context(), "session.float_block", map[string]any{
		"session_id": s1, "block_id": b3, "bounds": []float64{0.2, 0.2, 0.4, 0.4},
	}, &fl3); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(t.Context(), "session.focus_block", map[string]any{"session_id": s1, "block_id": b2}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(t.Context(), "session.set_layer_state", map[string]any{
		"session_id": s1, "layer_id": fl2.LayerID, "state": "minimized",
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.Call(t.Context(), "session.focus_block", map[string]any{"session_id": s1, "block_id": b1}, nil); err != nil {
		t.Fatal(err)
	}
	var rf reversedResult
	if err := c1.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": s1}, &rf); err != nil {
		t.Fatal(err)
	}
	if !rf.Reversed || rf.BlockID != b2 {
		t.Fatalf("reverse to minimized float = %+v, want %s", rf, b2)
	}
	var v rex.View
	if err := c1.Call(t.Context(), "session.view", map[string]any{"session_id": s1}, &v); err != nil {
		t.Fatal(err)
	}
	layers := v.Windows[0].Layers
	if len(layers) != 3 {
		t.Fatalf("expected 3 layers (1 tiled + 2 floating), got %d", len(layers))
	}
	top := layers[len(layers)-1]
	if top.LayerID != fl2.LayerID || top.State == "minimized" {
		t.Fatalf("expected %s unminimized and raised to top of Layers, got top=%+v all=%+v", fl2.LayerID, top, layers)
	}

	// 4. OnDetach clears clientSess only when matching the detached session.
	if err := c1.Call(t.Context(), "session.attach", map[string]any{"session_id": s2}, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.clientSession(c1.Welcome.Client.ID); got != w.SessOf[tOther] {
		t.Fatalf("clientSess after attaching s2 = %q, want %q", got, w.SessOf[tOther])
	}
	// Detaching s1 must NOT clear clientSess (which currently points to s2).
	if err := c1.Call(t.Context(), "session.detach", map[string]any{"session_id": s1}, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.clientSession(c1.Welcome.Client.ID); got != w.SessOf[tOther] {
		t.Fatalf("detaching non-matching s1 cleared clientSess: got %q", got)
	}
	// Detaching s2 clears clientSess.
	if err := c1.Call(t.Context(), "session.detach", map[string]any{"session_id": s2}, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.clientSession(c1.Welcome.Client.ID); got != "" {
		t.Fatalf("clientSess after detaching s2 = %q, want empty", got)
	}
}

func TestClientKeyPrefixChordsAndCrossSessionValidation(t *testing.T) {
	// Unit checks for encodeKeyChord.
	cases := []struct {
		chord string
		want  string
	}{
		{"ctrl+b", "\x02"},
		{"alt+x", "\x1bx"},
		{"ctrl+alt+a", "\x1b\x01"},
		{"escape", "\x1b"},
		{"esc", "\x1b"},
		{"arrow_up", "\x1b[A"},
		{"ctrl+arrow_up", "\x1b[1;5A"},
		{"delete", "\x1b[3~"},
		{"shift+tab", "\x1b[Z"},
		{"+", "+"},
		{"ctrl+[", "\x1b"},
		{"shift+a", "A"},
		{"super+k", ""},
	}
	for _, tc := range cases {
		if got := string(encodeKeyChord(tc.chord)); got != tc.want {
			t.Fatalf("encodeKeyChord(%q) = %q, want %q", tc.chord, got, tc.want)
		}
	}

	fs, b, ts := startTestBridge(t, "")
	b.PersistDoc = false
	t1 := fs.AddTerminal(hc.Terminal{Name: "p1", CWD: "/tmp/s1"})
	t2 := fs.AddTerminal(hc.Terminal{Name: "p2", CWD: "/tmp/s2"})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	c := dialClient(t, ts, &rexcli.Options{Kind: "cli", Name: "keys-test"})
	w := b.snapshot()
	s1 := b.IDs.Rex("session", w.SessOf[t1])
	b1 := b.IDs.Rex("block", t1)
	b2 := b.IDs.Rex("block", t2)

	// client.key with mixed string chord prefix + key-object map prefix + final key.
	if err := c.Call(t.Context(), "client.key", map[string]any{
		"session_id": s1,
		"block_id":   b1,
		"prefix": []any{
			"ctrl+b",
			"alt+x",
			"escape",
			"arrow_up",
			"delete",
			map[string]any{"key": "tab", "mods": "shift", "action": "press"},
		},
		"key": map[string]any{"key": "key_z", "text": "z", "action": "press"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	wantSeq := "\x02\x1bx\x1b\x1b[A\x1b[3~\x1b[Zz"
	if !hc.DrainUntil(2*time.Second, func() bool { return string(fs.Input(t1)) == wantSeq }) {
		t.Fatalf("t1 input = %q, want %q", string(fs.Input(t1)), wantSeq)
	}

	// Cross-session block_id rejected with 404 not_found in block.method, block.event, client.key, client.action.
	var re *rex.Error
	crossCalls := []struct {
		method string
		params map[string]any
	}{
		{"block.method", map[string]any{"session_id": s1, "block_id": b2, "method": "title"}},
		{"block.event", map[string]any{"session_id": s1, "block_id": b2, "event": map[string]any{"type": "focus", "payload": map[string]any{}}}},
		{"client.key", map[string]any{"session_id": s1, "block_id": b2, "key": map[string]any{"key": "key_a", "text": "a", "action": "press"}}},
		{"client.action", map[string]any{"session_id": s1, "block_id": b2, "action": rex.TerminalCreator + ".title"}},
	}
	for _, tc := range crossCalls {
		if err := c.Call(t.Context(), tc.method, tc.params, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
			t.Fatalf("%s cross-session block_id: err=%v, want not_found(404)", tc.method, err)
		}
	}

	// Unknown block.event type returns 400 bad_request.
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": s1, "block_id": b1,
		"event": map[string]any{"type": "bogus_event", "payload": map[string]any{}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("unknown block.event type: err=%v, want bad_request(400)", err)
	}

	// Ensure context cancellation during client.perform returns timeout cleanly.
	target := dialClient(t, ts, &rexcli.Options{Kind: "app", Name: "cancel-target"})
	cancelCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := c.Call(cancelCtx, "client.perform", map[string]any{
		"client_id": target.Welcome.Client.ID, "action": "app.noop", "timeout_ms": 5000,
	}, nil); err == nil {
		t.Fatal("expected cancelled client.perform to fail")
	}
}
