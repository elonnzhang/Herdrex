package common

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// oneSession is a backend with session s1 holding window w1 with blocks b1
// and b2, resizable through Sizer.
type oneSession struct {
	Common
	mu      sync.Mutex
	focused string
	pwd     string
	sizes   map[string]Size
	written map[string]string
}

func (o *oneSession) TerminalPwd(context.Context, *server.Client, api.BlockTarget) (*api.TerminalPwdResult, error) {
	return &api.TerminalPwdResult{Pwd: &o.pwd}, nil
}

func (o *oneSession) SessionList(context.Context, *server.Client) (*api.SessionListResult, error) {
	return &api.SessionListResult{Sessions: []api.SessionInfo{{SessionID: "s1", Label: "one"}}}, nil
}

func (o *oneSession) SessionView(_ context.Context, _ *server.Client, p *api.SessionViewParams) (*api.SessionViewResult, error) {
	if p.SessionID != "s1" {
		return nil, rex.NewError(rex.CodeNotFound, "session not found", 404)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	str := func(s string) *string { return &s }
	var blocks []api.BlockInfo
	for _, id := range []string{"b1", "b2"} {
		b := api.BlockInfo{BlockID: str(id)}
		if owner := o.Owner(id); owner != "" {
			b.Owner = &owner
		}
		blocks = append(blocks, b)
	}
	return &api.View{SessionID: str("s1"), ActiveWindowID: str("w1"), Windows: []api.WindowInfo{{
		WindowID: str("w1"), FocusedBlockID: str(o.focused),
		Layers: []api.LayerInfo{{LayerID: str("l1"), Kind: "tiled", Blocks: blocks}},
	}}}, nil
}

func (o *oneSession) SessionAttach(ctx context.Context, c *server.Client, p *api.SessionAttachParams) (*api.SessionAttachResult, error) {
	v, err := o.SessionView(ctx, c, p)
	if err != nil {
		return nil, err
	}
	o.Srv.Attach(c, p.SessionID)
	return &api.SessionAttachResult{ClientID: c.ID, View: *v}, nil
}

func (o *oneSession) SessionFocusBlock(_ context.Context, _ *server.Client, p *api.SessionFocusBlockParams) (*api.SessionFocusBlockResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.focused = *p.BlockID
	return &api.SessionFocusBlockResult{}, nil
}

func (o *oneSession) TerminalWrite(_ context.Context, _ *server.Client, t api.BlockTarget, p *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.written[t.BlockID] += p.Data
	return &api.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (o *oneSession) BlockSize(_ context.Context, t api.BlockTarget) (Size, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sizes[t.BlockID], nil
}

func (o *oneSession) ApplyBlockSize(_ context.Context, t api.BlockTarget, s Size) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sizes[t.BlockID] == s {
		return false, nil
	}
	o.sizes[t.BlockID] = s
	return true, nil
}

var _ Sizer = (*oneSession)(nil)

func serveOneSession(t *testing.T) (*oneSession, func() *client.Conn) {
	t.Helper()
	o, dial, _ := serveOneSessionURL(t)
	return o, dial
}

func serveOneSessionURL(t *testing.T) (*oneSession, func() *client.Conn, string) {
	t.Helper()
	o := &oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return o, func() *client.Conn {
		conn, err := client.Dial(t.Context(), hs.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}, hs.URL
}

func call(t *testing.T, conn *client.Conn, method string, payload, out any) {
	t.Helper()
	if err := conn.Call(t.Context(), method, payload, out); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

// attach attaches conn to s1 and returns its client ID.
func attach(t *testing.T, conn *client.Conn) api.SessionAttachResult {
	t.Helper()
	var r api.SessionAttachResult
	call(t, conn, "session.attach", map[string]any{"session_id": "s1"}, &r)
	return r
}

func nextEvent(t *testing.T, conn *client.Conn, typ string) json.RawMessage {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-conn.Events():
			if ev.Type == typ {
				return ev.Payload
			}
		case <-timeout:
			t.Fatalf("no %s event", typ)
		}
	}
}

func TestPerformAndReply(t *testing.T) {
	_, dial := serveOneSession(t)
	target, caller := dial(), dial()
	me := attach(t, target)
	var km api.ClientKeymapResult
	call(t, target, "client.keymap", map[string]any{"actions": []any{map[string]any{"name": "app.hello", "title": "Hello"}}}, &km)
	if len(km.Actions) == 0 || km.Bindings == nil {
		t.Fatalf("keymap = %+v; want terminal block actions and empty bindings", km)
	}

	var in api.ClientInspectResult
	call(t, caller, "client.inspect", map[string]any{"client_id": me.ClientID}, &in)
	if in.Client.ClientID != me.ClientID || len(in.Actions) != 1 || in.Actions[0].Name != "app.hello" {
		t.Fatalf("inspect = %+v", in)
	}
	if err := caller.Call(t.Context(), "client.perform", map[string]any{"client_id": me.ClientID, "action": "app.nope"}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Fatalf("perform of an undeclared action: %v", err)
	}

	done := make(chan error, 1)
	var res api.ClientPerformResult
	go func() {
		done <- caller.Call(t.Context(), "client.perform", map[string]any{"client_id": me.ClientID, "action": "app.hello"}, &res)
	}()
	var req struct {
		CallID string `json:"call_id"`
	}
	if err := json.Unmarshal(nextEvent(t, target, "client_perform_requested"), &req); err != nil {
		t.Fatal(err)
	}
	if err := caller.Call(t.Context(), "client.reply", map[string]any{"call_id": req.CallID, "result": 1}, nil); codeOf(err) != rex.CodeRefused {
		t.Fatalf("reply from another client: %v; want refused", err)
	}
	call(t, target, "client.reply", map[string]any{"call_id": req.CallID, "result": map[string]any{"ok": true}}, nil)
	if err := <-done; err != nil || res.PerformedBy != me.ClientID || string(res.Result) != `{"ok":true}` {
		t.Fatalf("perform = %+v, %v", res, err)
	}
}

func TestOwnerSizes(t *testing.T) {
	o, dial := serveOneSession(t)
	a, b := dial(), dial()
	ida, idb := attach(t, a), attach(t, b)

	var bc *server.Client
	for _, cl := range o.Srv.Clients() {
		if cl.ID == idb.ClientID {
			bc = cl
		}
	}
	o.WantSize(bc, "b2", Size{Cols: 90, Rows: 20})
	if s, _ := o.BlockSize(t.Context(), api.BlockTarget{SessionID: "s1", BlockID: "b2"}); s.Cols != 0 {
		t.Fatalf("WantSize applied a size: %+v", s)
	}
	o.ClaimCreated(bc, "s1", "b2")
	o.ClaimCreated(nil, "s1", "b2")
	if o.Owner("b2") != idb.ClientID {
		t.Fatalf("owner of a created block = %q; want its creator", o.Owner("b2"))
	}
	if s, _ := o.BlockSize(t.Context(), api.BlockTarget{SessionID: "s1", BlockID: "b2"}); s.Cols != 90 || s.Rows != 20 || s.CellWidthPx != defaultCellW {
		t.Fatalf("size of a created block = %+v; want the one its creator wanted", s)
	}

	var own api.SessionOwnBlockResult
	call(t, a, "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"b1"}}, &own)
	if len(own.Blocks) != 1 || *own.Blocks[0].Owner != ida.ClientID || o.Owner("b1") != ida.ClientID {
		t.Fatalf("own_block = %+v", own)
	}
	if err := a.Call(t.Context(), "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"zz"}}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("own_block of a foreign block: %v", err)
	}
	resize := func(conn *client.Conn, cols, rows int) {
		call(t, conn, "block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": "resize",
			"args": map[string]any{"columns": cols, "rows": rows}}, nil)
	}
	resize(b, 100, 30)
	if s, _ := o.BlockSize(t.Context(), api.BlockTarget{SessionID: "s1", BlockID: "b1"}); s.Cols != 0 {
		t.Fatalf("a non-owner's resize applied: %+v", s)
	}
	resize(a, 80, 24)
	var size api.TerminalSizeResult
	call(t, b, "block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": "size"}, &size)
	if size.Columns != 80 || size.Rows != 24 || *size.Owner != ida.ClientID || len(size.Desired) != 2 {
		t.Fatalf("size = %+v", size)
	}

	call(t, b, "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"b1"}, "mode": "request"}, nil)
	if o.Owner("b1") != ida.ClientID {
		t.Fatal("a request took an owned block")
	}
	a.Close()
	deadline := time.Now().Add(5 * time.Second)
	handedOver := func() bool {
		s, _ := o.BlockSize(t.Context(), api.BlockTarget{SessionID: "s1", BlockID: "b1"})
		return o.Owner("b1") == idb.ClientID && s.Cols == 100 && s.Rows == 30
	}
	for !handedOver() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !handedOver() {
		s, _ := o.BlockSize(t.Context(), api.BlockTarget{SessionID: "s1", BlockID: "b1"})
		t.Fatalf("after the owner left: owner %q, size %+v; want the waiting client and its size", o.Owner("b1"), s)
	}
}

func TestConfigGenerationAndAttachedSession(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	var km api.ClientKeymapResult
	call(t, conn, "client.keymap", map[string]any{}, &km)
	if km.Config.Generation != 1 {
		t.Fatalf("generation at start = %d; want 1", km.Config.Generation)
	}
	var reload api.ServerConfigReloadResult
	call(t, conn, "server.config_reload", map[string]any{}, &reload)
	if reload.Generation != 2 || o.ConfigGeneration() != 2 {
		t.Fatalf("generation after a reload = %d; want 2", reload.Generation)
	}

	id := attach(t, conn).ClientID
	session := func() string {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.clientSession[id]
	}
	if session() != "s1" {
		t.Fatalf("session after attach = %q; want s1", session())
	}
	call(t, conn, "session.detach", map[string]any{"session_id": "s1"}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for session() != "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if session() != "" {
		t.Fatalf("session after detach = %q; want none", session())
	}
}

func TestFocusHistoryAndAction(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	call(t, conn, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, conn, "session.focus_block", map[string]any{"session_id": "s1", "block_id": "b2"}, nil)
	var rev api.FocusHistoryReverseResult
	call(t, conn, "focus_history.reverse", map[string]any{}, &rev)
	if !rev.Reversed || *rev.BlockID != "b1" || o.focused != "b1" {
		t.Fatalf("reverse = %+v, focused %s; want b1", rev, o.focused)
	}

	var help struct {
		Methods []json.RawMessage `json:"methods"`
	}
	call(t, conn, "session.help", map[string]any{"session_id": "s1"}, &help)
	if len(help.Methods) == 0 {
		t.Fatal("session.help returned no methods")
	}
	if err := conn.Call(t.Context(), "session.help", map[string]any{"session_id": "nope"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("session.help of an unknown session: %v", err)
	}

	var act api.ClientActionResult
	call(t, conn, "client.action", map[string]any{"action": rex.TerminalCreator + ".write", "session_id": "s1", "args": map[string]any{"data": "ls\r"}}, &act)
	if o.written["b1"] != "ls\r" || act.ClientActions == nil {
		t.Fatalf("action wrote %v, result %+v; want ls to the focused block", o.written, act)
	}
	if err := conn.Call(t.Context(), "client.action", map[string]any{"action": "app.unknown"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("unknown action: %v", err)
	}
}

// twoSessions is oneSession with a second session s2. moved lists the
// blocks of s1 that are in s2 instead, as after session.transfer_window.
type twoSessions struct {
	oneSession
	moved map[string]bool
}

func (o *twoSessions) SessionList(context.Context, *server.Client) (*api.SessionListResult, error) {
	return &api.SessionListResult{Sessions: []api.SessionInfo{{SessionID: "s1", Label: "one"}, {SessionID: "s2", Label: "two"}}}, nil
}

func (o *twoSessions) SessionView(_ context.Context, _ *server.Client, p *api.SessionViewParams) (*api.SessionViewResult, error) {
	if p.SessionID != "s1" && p.SessionID != "s2" {
		return nil, rex.NewError(rex.CodeSessionNotFound, "session not found", 404)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	str := func(s string) *string { return &s }
	var blocks []api.BlockInfo
	focused := ""
	for _, id := range []string{"b1", "b2"} {
		if o.moved[id] == (p.SessionID == "s2") {
			blocks = append(blocks, api.BlockInfo{BlockID: str(id)})
			if focused == "" {
				focused = id
			}
		}
	}
	if p.SessionID == "s1" && slices.ContainsFunc(blocks, func(b api.BlockInfo) bool { return *b.BlockID == o.focused }) {
		focused = o.focused
	}
	w := "w-" + p.SessionID
	return &api.View{SessionID: str(p.SessionID), ActiveWindowID: str(w), Windows: []api.WindowInfo{{
		WindowID: str(w), FocusedBlockID: str(focused),
		Layers: []api.LayerInfo{{LayerID: str("l-" + p.SessionID), Kind: "tiled", Blocks: blocks}},
	}}}, nil
}

func (o *twoSessions) SessionAttach(ctx context.Context, c *server.Client, p *api.SessionAttachParams) (*api.SessionAttachResult, error) {
	v, err := o.SessionView(ctx, c, &api.SessionViewParams{SessionID: p.SessionID})
	if err != nil {
		return nil, err
	}
	o.Srv.Attach(c, p.SessionID)
	return &api.SessionAttachResult{ClientID: c.ID, View: *v}, nil
}

func (o *twoSessions) SessionTransferWindow(_ context.Context, _ *server.Client, p *api.SessionTransferWindowParams) (*api.SessionTransferWindowResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.moved["b1"], o.moved["b2"] = true, true
	return &api.SessionTransferWindowResult{}, nil
}

func serveTwoSessions(t *testing.T) (*twoSessions, func() *client.Conn) {
	t.Helper()
	o := &twoSessions{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}, moved: map[string]bool{}}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return o, func() *client.Conn {
		conn, err := client.Dial(t.Context(), hs.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// After session.transfer_window moves a window, Common knows its blocks
// are in the new session: an owner not attached there loses them, and
// detaching from the new session releases them.
func TestTransferWindowMovesOwnership(t *testing.T) {
	o, dial := serveTwoSessions(t)
	a, b := dial(), dial()
	ida := attach(t, a).ClientID
	call(t, b, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, b, "session.attach", map[string]any{"session_id": "s2"}, nil)
	idb := ""
	for _, cl := range o.Srv.Clients() {
		if cl.ID != ida {
			idb = cl.ID
		}
	}
	call(t, a, "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"b1"}}, nil)
	call(t, b, "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"b2"}}, nil)

	call(t, b, "session.transfer_window", map[string]any{"session_id": "s1", "window_id": "w-s1", "to_session_id": "s2"}, nil)
	if o.Owner("b1") != "" {
		t.Fatalf("b1 owner = %q after moving to a session its owner is not in; want none", o.Owner("b1"))
	}
	if o.Owner("b2") != idb {
		t.Fatalf("b2 owner = %q; want %q, attached to both sessions", o.Owner("b2"), idb)
	}
	o.mu.Lock()
	got := o.blockSession["b2"]
	o.mu.Unlock()
	if got != "s2" {
		t.Fatalf("b2 recorded in %q; want s2", got)
	}

	call(t, b, "session.detach", map[string]any{"session_id": "s2"}, nil)
	waitFor(t, "b2 to lose its owner", func() bool { return o.Owner("b2") == "" })
}

// release finds a block's session when it moved without Common seeing it.
func TestReleaseFindsMovedBlock(t *testing.T) {
	o, dial := serveTwoSessions(t)
	a := dial()
	call(t, a, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, a, "session.attach", map[string]any{"session_id": "s2"}, nil)
	call(t, a, "session.own_block", map[string]any{"session_id": "s1", "block_ids": []string{"b1"}}, nil)
	o.mu.Lock()
	o.moved["b1"] = true // moved by the multiplexer, not through Rex
	o.mu.Unlock()
	call(t, a, "session.detach", map[string]any{"session_id": "s2"}, nil)
	waitFor(t, "b1 to lose its owner", func() bool { return o.Owner("b1") == "" })
	o.mu.Lock()
	got := o.blockSession["b1"]
	o.mu.Unlock()
	if got != "s2" {
		t.Fatalf("b1 recorded in %q; want s2", got)
	}
}

// Without session_id, resize and size find the block's session: a made-up
// block_id fails and leaves no size behind, and size_changed reaches the
// block's session.
func TestTopLevelResizeWithoutSession(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	err := conn.Call(t.Context(), rex.TerminalCreator+".resize", map[string]any{"block_id": "nope", "columns": 80, "rows": 24}, nil)
	if codeOf(err) != rex.CodeNotFound {
		t.Fatalf("resize of an unknown block: %v; want not_found", err)
	}
	if err := conn.Call(t.Context(), rex.TerminalCreator+".size", map[string]any{"block_id": "nope"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("size of an unknown block: %v; want not_found", err)
	}
	o.mu.Lock()
	_, kept := o.desired["nope"]
	o.mu.Unlock()
	if kept {
		t.Fatal("a resize of an unknown block was recorded")
	}

	call(t, conn, rex.TerminalCreator+".resize", map[string]any{"block_id": "b1", "columns": 90, "rows": 30}, nil)
	var ev struct {
		SessionID string `json:"session_id"`
		Event     struct {
			Type    string `json:"type"`
			Payload struct {
				Name    string         `json:"name"`
				Payload map[string]any `json:"payload"`
			} `json:"payload"`
		} `json:"event"`
	}
	for ev.Event.Payload.Name != "size_changed" {
		if err := json.Unmarshal(nextEvent(t, conn, "session_event"), &ev); err != nil {
			t.Fatal(err)
		}
	}
	if ev.SessionID != "s1" {
		t.Fatalf("size_changed went to session %q; want s1", ev.SessionID)
	}
	if owner, ok := ev.Event.Payload.Payload["owner"].(map[string]any); !ok || len(owner) != 0 {
		t.Fatalf("size_changed.owner = %#v; want {} for a client's resize", ev.Event.Payload.Payload["owner"])
	}
	var size api.TerminalSizeResult
	call(t, conn, rex.TerminalCreator+".size", map[string]any{"block_id": "b1"}, &size)
	if size.Columns != 90 || size.Rows != 30 {
		t.Fatalf("size = %+v; want 90x30", size)
	}
}

func TestFocusHistoryCursorAndUnattached(t *testing.T) {
	o, dial := serveOneSession(t)
	app := dial()
	call(t, app, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, app, "session.focus_block", map[string]any{"session_id": "s1", "block_id": "b2"}, nil)
	if err := app.Call(t.Context(), "focus_history.reverse", map[string]any{"cursor": -1}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("negative cursor: %v; want bad_request", err)
	}

	// A CLI on the same host shares the principal's history but is
	// attached nowhere; it still knows focus is on b2 and goes back to b1.
	cli := dial()
	var rev api.FocusHistoryReverseResult
	call(t, cli, "focus_history.reverse", map[string]any{}, &rev)
	if !rev.Reversed || *rev.BlockID != "b1" {
		t.Fatalf("unattached reverse = %+v; want b1", rev)
	}
	o.mu.Lock()
	focused := o.focused
	o.mu.Unlock()
	if focused != "b1" {
		t.Fatalf("focused = %s; want b1", focused)
	}
}

// Detaching from one session leaves the client's blocks in another alone,
// even one it is not attached to.
func TestDetachLeavesOtherSessions(t *testing.T) {
	o, dial := serveTwoSessions(t)
	a := dial()
	call(t, a, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, a, "session.attach", map[string]any{"session_id": "s2"}, nil)
	o.mu.Lock()
	o.moved["b2"] = true
	o.mu.Unlock()
	call(t, a, "session.own_block", map[string]any{"session_id": "s2", "block_ids": []string{"b2"}}, nil)
	owner := o.Owner("b2")
	call(t, a, "session.detach", map[string]any{"session_id": "s2"}, nil)
	waitFor(t, "b2 to lose its owner", func() bool { return o.Owner("b2") == "" })
	o.mu.Lock()
	o.owners["b2"] = owner // owned in s2, which the client is no longer in
	o.mu.Unlock()
	call(t, a, "session.detach", map[string]any{"session_id": "s1"}, nil)
	time.Sleep(50 * time.Millisecond)
	if o.Owner("b2") != owner {
		t.Fatalf("b2 owner = %q after detaching from s1; want %q", o.Owner("b2"), owner)
	}
}

func TestPreview4MethodsAndRevisions(t *testing.T) {
	o, dial := serveOneSession(t)
	s := httptest.NewServer(o.Srv)
	t.Cleanup(s.Close)

	// Revision 64 client gets revision_too_low for both revision 66 and 68 methods.
	old64, err := client.Dial(t.Context(), s.URL, &client.Options{APIRevision: 64})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old64.Close() })
	if err := old64.Call(t.Context(), "server.pairing.admit", map[string]any{"device_id": "nodekey:abc"}, nil); codeOf(err) != rex.CodeRevisionTooLow {
		t.Fatalf("server.pairing.admit at rev 64: %v, want revision_too_low", err)
	}
	if err := old64.Call(t.Context(), "server.focus_history.reverse", map[string]any{}, nil); codeOf(err) != rex.CodeRevisionTooLow {
		t.Fatalf("server.focus_history.reverse at rev 64: %v, want revision_too_low", err)
	}

	// Revision 66 allows server.pairing.admit (validation errors -> bad_request,
	// a validated device -> not_supported), but still rejects server.focus_history.reverse (rev 68).
	c66, err := client.Dial(t.Context(), s.URL, &client.Options{APIRevision: 66})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c66.Close() })
	if err := c66.Call(t.Context(), "server.pairing.admit", map[string]any{}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("server.pairing.admit without device_id at rev 66: %v, want bad_request", err)
	}
	if err := c66.Call(t.Context(), "server.pairing.admit", map[string]any{"device_id": "nodekey:abc"}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("server.pairing.admit with bad device_id at rev 66: %v, want bad_request", err)
	}
	validDevice := "nodekey:" + strings.Repeat("ab", 32)
	if err := c66.CallForwarded(t.Context(), "client:c1", "server.pairing.admit", map[string]any{"device_id": validDevice}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Fatalf("server.pairing.admit at rev 66: %v, want not_supported", err)
	}
	if err := c66.Call(t.Context(), "server.focus_history.reverse", map[string]any{}, nil); codeOf(err) != rex.CodeRevisionTooLow {
		t.Fatalf("server.focus_history.reverse at rev 66: %v, want revision_too_low", err)
	}

	// Revision 69 client: server.focus_history.reverse behaves identically to focus_history.reverse.
	conn := dial()
	if conn.Welcome.APIRevision != 69 {
		t.Fatalf("welcome api_revision = %d, want 69", conn.Welcome.APIRevision)
	}
	call(t, conn, "session.attach", map[string]any{"session_id": "s1"}, nil)
	call(t, conn, "session.focus_block", map[string]any{"session_id": "s1", "block_id": "b2"}, nil)
	var rev api.ServerFocusHistoryReverseResult
	call(t, conn, "server.focus_history.reverse", map[string]any{}, &rev)
	if !rev.Reversed || *rev.BlockID != "b1" || o.focused != "b1" {
		t.Fatalf("server.focus_history.reverse = %+v, focused %s; want b1", rev, o.focused)
	}
}

type withViewerCreator struct {
	oneSession
}

func (w *withViewerCreator) BlockCreatorList(ctx context.Context, c *server.Client) (*api.BlockCreatorListResult, error) {
	res, err := w.Common.BlockCreatorList(ctx, c)
	if err != nil {
		return nil, err
	}
	res.Creators = append(res.Creators, CreatorForRevision(ViewerCreator(w.HostID), c.Revision()))
	return res, nil
}

func TestClientKeymapBlockKeys(t *testing.T) {
	o := &withViewerCreator{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}}
	o.Srv = server.New()
	o.Self = o
	Register(o.Srv, o)
	s := httptest.NewServer(o.Srv)
	t.Cleanup(s.Close)

	conn, err := client.Dial(t.Context(), s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	var km api.ClientKeymapResult
	call(t, conn, "client.keymap", map[string]any{}, &km)
	byName := map[string]api.ClientInspectResultAction{}
	for _, a := range km.Actions {
		byName[a.Name] = a
	}
	sd, ok := byName[rex.ViewerCreator+".scroll_down"]
	if !ok {
		t.Fatalf("client.keymap missing %s.scroll_down", rex.ViewerCreator)
	}
	var gotKeys []string
	for _, k := range sd.Keys {
		gotKeys = append(gotKeys, k.Key)
	}
	if !slices.Equal(gotKeys, []string{"j", "down"}) {
		t.Fatalf("scroll_down keys = %q, want [j down]", gotKeys)
	}
	cl, ok := byName[rex.TerminalCreator+".clear"]
	if !ok || api.Val(cl.Title) != "Clear Terminal" {
		t.Fatalf("terminal.clear action = %+v", cl)
	}
}

// Rex 1.1.0-preview.4 added keys and action metadata at API revision 69: a
// connection that agreed on an older revision gets block creators, their
// methods, client.keymap actions and client.inspect actions without them.
func TestPreview4MetadataFollowsRevision(t *testing.T) {
	o := &withViewerCreator{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}}
	o.Srv = server.New()
	o.Self = o
	if err := Register(o.Srv, o); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(o.Srv)
	t.Cleanup(s.Close)
	dial := func(rev int) *client.Conn {
		c, err := client.Dial(t.Context(), s.URL, &client.Options{APIRevision: rev, DisableEvents: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	old, cur := dial(64), dial(69)

	for _, tc := range []struct {
		name  string
		conn  *client.Conn
		eller bool
		keys  int
	}{
		{"64", old, false, 0},
		{"69", cur, true, 45},
	} {
		var list api.BlockCreatorListResult
		call(t, tc.conn, "block_creator.list", nil, &list)
		byName := map[string]api.Creator{}
		for _, c := range list.Creators {
			byName[c.Name] = c
		}
		v, ok := byName[rex.ViewerCreator]
		if !ok {
			t.Fatalf("rev %s: block_creator.list missing the viewer", tc.name)
		}
		if len(v.API.Keys) != tc.keys {
			t.Errorf("rev %s: viewer api.keys = %d, want %d", tc.name, len(v.API.Keys), tc.keys)
		}
		if got := v.API.Methods["scroll_down"].Action != nil; got != tc.eller {
			t.Errorf("rev %s: viewer scroll_down action = %v, want %v", tc.name, got, tc.eller)
		}
		term := byName[rex.TerminalCreator]
		if got := term.API.Methods["clear"].Action != nil; got != tc.eller {
			t.Errorf("rev %s: terminal clear action = %v, want %v", tc.name, got, tc.eller)
		}
		if len(term.API.Methods["clear"].Actions) == 0 {
			t.Errorf("rev %s: terminal clear lost its actions list", tc.name)
		}

		var km api.ClientKeymapResult
		call(t, tc.conn, "client.keymap", map[string]any{"actions": []map[string]any{
			{"name": "mine", "title": "Mine", "keys": []map[string]any{{"key": "z", "title": "Mine"}}},
		}}, &km)
		var scroll *api.ClientInspectResultAction
		for i := range km.Actions {
			if km.Actions[i].Name == rex.ViewerCreator+".scroll_down" {
				scroll = &km.Actions[i]
			}
		}
		if scroll == nil {
			t.Fatalf("rev %s: client.keymap missing viewer.scroll_down", tc.name)
		}
		if tc.eller {
			var got []string
			for _, k := range scroll.Keys {
				got = append(got, k.Key)
			}
			if !slices.Equal(got, []string{"j", "down"}) {
				t.Errorf("rev %s: scroll_down keys = %q, want [j down]", tc.name, got)
			}
		} else if len(scroll.Keys) != 0 || api.Val(scroll.Title) != "" {
			t.Errorf("rev %s: scroll_down = %+v, want no keys and no title", tc.name, scroll)
		}
	}

	// The caller's revision decides what client.inspect shows of another
	// client's declared actions, not the target's.
	for _, tc := range []struct {
		name     string
		from, to *client.Conn
		keys     bool
	}{
		{"64 sees 64", old, old, false},
		{"64 sees 69", old, cur, false},
		{"69 sees 64", cur, old, true},
		{"69 sees 69", cur, cur, true},
	} {
		var insp api.ClientInspectResult
		call(t, tc.from, "client.inspect", map[string]any{"client_id": tc.to.Welcome.Client.ID}, &insp)
		var mine *api.ClientInspectResultAction
		for i := range insp.Actions {
			if insp.Actions[i].Name == "mine" {
				mine = &insp.Actions[i]
			}
		}
		if mine == nil {
			t.Fatalf("%s: inspect has no declared action", tc.name)
		}
		if got := len(mine.Keys) > 0; got != tc.keys {
			t.Errorf("%s: inspect action keys = %v, want %v", tc.name, mine.Keys, tc.keys)
		}
	}
}

func TestPairingAdmitValidation(t *testing.T) {
	_, dial := serveOneSession(t)
	unattached, attached := dial(), dial()
	attach(t, attached)

	const (
		needBlock = "without a block, the request must say which client the device is, in forwarded_for. To reach the server that runs a block, set session_id and block_id"
		localBlk  = "the block runs on this server, so there is no other server to admit the device. Open the block's data streams on this connection"
		badDevice = `device_id is not a device ID. A device ID is "nodekey:" followed by 64 hex digits, as the pairing status shows it`
	)
	goodDevice := "nodekey:" + strings.Repeat("ab", 32)
	cases := []struct {
		name    string
		conn    *client.Conn
		ff      string
		payload map[string]any
		code    string
		msg     string
	}{
		{"nothing", attached, "", map[string]any{}, rex.CodeBadRequest, needBlock},
		{"no block missing device", attached, "", nil, rex.CodeBadRequest, needBlock},
		{"bad forwarded_for", attached, "bogus", map[string]any{}, rex.CodeBadRequest, `forwarded_for: client ID must start with "client:": "bogus"`},
		{"bad type device before forwarded_for", attached, "bogus", map[string]any{"device_id": 5}, rex.CodeBadRequest,
			"json: cannot unmarshal number into Go struct field ServerPairingAdmitParams.device_id of type string"},
		{"session unattached", unattached, "", map[string]any{"session_id": "s1"}, rex.CodeConflict, "stream is not attached to session s1"},
		{"session only", attached, "", map[string]any{"session_id": "s1"}, rex.CodeBadRequest, "set session_id and block_id together, or neither"},
		{"block only", attached, "", map[string]any{"block_id": "b1"}, rex.CodeBadRequest, "set session_id and block_id together, or neither"},
		{"local block", attached, "", map[string]any{"session_id": "s1", "block_id": "b1"}, rex.CodeNotSupported, localBlk},
		{"local block without device", attached, "", map[string]any{"session_id": "s1", "block_id": "b1", "device_id": "bad"}, rex.CodeNotSupported, localBlk},
		{"unknown block", attached, "", map[string]any{"session_id": "s1", "block_id": "nope"}, rex.CodeNotFound, "block not found: nope"},
		{"missing device", attached, "client:c1", map[string]any{}, rex.CodeBadRequest, "device_id is required"},
		{"bad device", attached, "client:c1", map[string]any{"device_id": "nodekey:abc"}, rex.CodeBadRequest, badDevice},
		{"valid device", attached, "client:c1", map[string]any{"device_id": goodDevice}, rex.CodeNotSupported, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out map[string]any
			err := tc.conn.CallForwarded(t.Context(), tc.ff, "server.pairing.admit", tc.payload, &out)
			var re *rex.Error
			if !errors.As(err, &re) {
				t.Fatalf("err = %v; want %s", err, tc.code)
			}
			if re.Code != tc.code {
				t.Fatalf("code = %s (%s); want %s", re.Code, re.Message, tc.code)
			}
			if tc.msg != "" && re.Message != tc.msg {
				t.Fatalf("message = %q; want %q", re.Message, tc.msg)
			}
		})
	}
}
