package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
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

func (o *oneSession) TerminalPwd(context.Context, *server.Client, BlockTarget) (*TerminalPwdResult, error) {
	return &TerminalPwdResult{Pwd: &o.pwd}, nil
}

func (o *oneSession) SessionList(context.Context, *server.Client) (*SessionListResult, error) {
	return &SessionListResult{Sessions: []SessionInfo{{SessionID: "s1", Label: "one"}}}, nil
}

func (o *oneSession) SessionView(_ context.Context, _ *server.Client, p *SessionViewParams) (*SessionViewResult, error) {
	if p.SessionID != "s1" {
		return nil, rex.NewError(rex.CodeNotFound, "session not found", 404)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	str := func(s string) *string { return &s }
	var blocks []BlockInfo
	for _, id := range []string{"b1", "b2"} {
		b := BlockInfo{BlockID: str(id)}
		if owner := o.Owner(id); owner != "" {
			b.Owner = &owner
		}
		blocks = append(blocks, b)
	}
	return &View{SessionID: str("s1"), ActiveWindowID: str("w1"), Windows: []WindowInfo{{
		WindowID: str("w1"), FocusedBlockID: str(o.focused),
		Layers: []LayerInfo{{LayerID: str("l1"), Kind: "tiled", Blocks: blocks}},
	}}}, nil
}

func (o *oneSession) SessionAttach(ctx context.Context, c *server.Client, p *SessionAttachParams) (*SessionAttachResult, error) {
	v, err := o.SessionView(ctx, c, p)
	if err != nil {
		return nil, err
	}
	o.Srv.Attach(c, p.SessionID)
	return &SessionAttachResult{ClientID: c.ID, View: *v}, nil
}

func (o *oneSession) SessionFocusBlock(_ context.Context, _ *server.Client, p *SessionFocusBlockParams) (*SessionFocusBlockResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.focused = *p.BlockID
	return &SessionFocusBlockResult{}, nil
}

func (o *oneSession) TerminalWrite(_ context.Context, _ *server.Client, t BlockTarget, p *TerminalWriteParams) (*TerminalWriteResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.written[t.BlockID] += p.Data
	return &TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (o *oneSession) BlockSize(_ context.Context, t BlockTarget) (Size, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sizes[t.BlockID], nil
}

func (o *oneSession) ApplyBlockSize(_ context.Context, t BlockTarget, s Size) (bool, error) {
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
func attach(t *testing.T, conn *client.Conn) SessionAttachResult {
	t.Helper()
	var r SessionAttachResult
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
	var km ClientKeymapResult
	call(t, target, "client.keymap", map[string]any{"actions": []any{map[string]any{"name": "app.hello", "title": "Hello"}}}, &km)
	if len(km.Actions) == 0 || km.Bindings == nil {
		t.Fatalf("keymap = %+v; want terminal block actions and empty bindings", km)
	}

	var in ClientInspectResult
	call(t, caller, "client.inspect", map[string]any{"client_id": me.ClientID}, &in)
	if in.Client.ClientID != me.ClientID || len(in.Actions) != 1 || in.Actions[0].Name != "app.hello" {
		t.Fatalf("inspect = %+v", in)
	}
	if err := caller.Call(t.Context(), "client.perform", map[string]any{"client_id": me.ClientID, "action": "app.nope"}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Fatalf("perform of an undeclared action: %v", err)
	}

	done := make(chan error, 1)
	var res ClientPerformResult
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
	if s, _ := o.BlockSize(t.Context(), BlockTarget{"s1", "b2"}); s.Cols != 0 {
		t.Fatalf("WantSize applied a size: %+v", s)
	}
	o.ClaimCreated(bc, "s1", "b2")
	o.ClaimCreated(nil, "s1", "b2")
	if o.Owner("b2") != idb.ClientID {
		t.Fatalf("owner of a created block = %q; want its creator", o.Owner("b2"))
	}
	if s, _ := o.BlockSize(t.Context(), BlockTarget{"s1", "b2"}); s.Cols != 90 || s.Rows != 20 || s.CellWidthPx != defaultCellW {
		t.Fatalf("size of a created block = %+v; want the one its creator wanted", s)
	}

	var own SessionOwnBlockResult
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
	if s, _ := o.BlockSize(t.Context(), BlockTarget{"s1", "b1"}); s.Cols != 0 {
		t.Fatalf("a non-owner's resize applied: %+v", s)
	}
	resize(a, 80, 24)
	var size TerminalSizeResult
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
		s, _ := o.BlockSize(t.Context(), BlockTarget{"s1", "b1"})
		return o.Owner("b1") == idb.ClientID && s.Cols == 100 && s.Rows == 30
	}
	for !handedOver() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !handedOver() {
		s, _ := o.BlockSize(t.Context(), BlockTarget{"s1", "b1"})
		t.Fatalf("after the owner left: owner %q, size %+v; want the waiting client and its size", o.Owner("b1"), s)
	}
}

func TestConfigGenerationAndAttachedSession(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	var km ClientKeymapResult
	call(t, conn, "client.keymap", map[string]any{}, &km)
	if km.Config.Generation != 1 {
		t.Fatalf("generation at start = %d; want 1", km.Config.Generation)
	}
	var reload ServerConfigReloadResult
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
	var rev FocusHistoryReverseResult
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

	var act ClientActionResult
	call(t, conn, "client.action", map[string]any{"action": rex.TerminalCreator + ".write", "session_id": "s1", "args": map[string]any{"data": "ls\r"}}, &act)
	if o.written["b1"] != "ls\r" || act.ClientActions == nil {
		t.Fatalf("action wrote %v, result %+v; want ls to the focused block", o.written, act)
	}
	if err := conn.Call(t.Context(), "client.action", map[string]any{"action": "app.unknown"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("unknown action: %v", err)
	}
}
