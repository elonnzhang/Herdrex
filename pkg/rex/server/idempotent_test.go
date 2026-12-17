package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A repeated idempotency_key from the same caller returns the first result
// without running the method again, also on a new connection; a failed call
// is not remembered; keys over 128 bytes are refused, as on the real server.
func TestIdempotencyKey(t *testing.T) {
	s, url := newServer(t)
	runs := 0
	fail := false
	s.HandleIdempotent("x.create", 0, func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		runs++
		if fail {
			return nil, rex.NewError(rex.CodeConflict, "no", 400)
		}
		return map[string]any{"n": runs}, nil
	})
	call := func(key string) (int, error) {
		var r struct{ N int }
		err := dial(t, url, "").Call(ctx(t), "x.create", map[string]any{"idempotency_key": key}, &r)
		return r.N, err
	}
	if n, err := call("a"); err != nil || n != 1 {
		t.Fatalf("first: %d %v", n, err)
	}
	if n, err := call("a"); err != nil || n != 1 || runs != 1 {
		t.Fatalf("repeat: %d %v runs=%d", n, err, runs)
	}
	if n, _ := call("b"); n != 2 {
		t.Fatalf("other key: %d", n)
	}
	fail = true
	if _, err := call("c"); err == nil {
		t.Fatal("failing call succeeded")
	}
	fail = false
	if n, err := call("c"); err != nil || n != 4 {
		t.Fatalf("retry after failure: %d %v", n, err)
	}
	var re *rex.Error
	_, err := call(strings.Repeat("k", 129))
	if !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Message != "idempotency_key is 129 bytes, and the limit is 128" {
		t.Fatalf("long key: %v", err)
	}
}

// ReverseFocus goes to the newest other place, and the cursor it returns
// steps further back; filters skip places, and gone places are skipped.
func TestFocusHistory(t *testing.T) {
	s, url := newServer(t)
	var c *rexsvr.Client
	s.Handle("x.who", func(ctx context.Context, cl *rexsvr.Client, _ json.RawMessage) (any, error) {
		c = cl
		return nil, nil
	})
	if err := dial(t, url, "").Call(ctx(t), "x.who", nil, nil); err != nil {
		t.Fatal(err)
	}
	at := func(w, b string) rexsvr.Place { return rexsvr.Place{SessionID: "session:1", WindowID: w, BlockID: b} }
	A, B, D, C := at("window:1", "block:a"), at("window:1", "block:b"), at("window:2", "block:d"), at("window:1", "block:c")
	for _, p := range []rexsvr.Place{A, B, D, C} {
		s.RecordFocus(c, p)
	}
	all := func(rexsvr.Place) bool { return true }
	p, cur, ok := s.ReverseFocus(c, C, rexsvr.PlaceFilter{}, 0, all)
	if !ok || p != D {
		t.Fatalf("first step: %v %v", p, ok)
	}
	s.RecordFocus(c, D)
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, 0, all); p != C {
		t.Fatalf("toggle: %v", p)
	}
	p, cur, _ = s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, cur, all)
	if p != B {
		t.Fatalf("cursor step: %v", p)
	}
	p, cur, _ = s.ReverseFocus(c, B, rexsvr.PlaceFilter{}, cur, all)
	if p != A {
		t.Fatalf("second cursor step: %v", p)
	}
	if _, _, ok := s.ReverseFocus(c, A, rexsvr.PlaceFilter{}, cur, all); ok {
		t.Fatal("stepped past the oldest place")
	}
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{NotWindowID: "window:1"}, 0, all); p != (rexsvr.Place{}) {
		t.Fatalf("not_window_id: %v", p)
	}
	gone := func(p rexsvr.Place) bool { return p != C }
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, 0, gone); p != B {
		t.Fatalf("skipping a gone place: %v", p)
	}
}

// Each client has its own focus history, even when two clients share the same
// anonymous principal. Reconnecting with reconnect_token keeps the client ID
// and its focus history.
func TestFocusHistoryPerClientAndReconnect(t *testing.T) {
	s, url := newServer(t)
	var muClient = make(chan *rexsvr.Client, 4)
	s.Handle("x.who", func(ctx context.Context, cl *rexsvr.Client, _ json.RawMessage) (any, error) {
		muClient <- cl
		return nil, nil
	})
	c1 := dial(t, url, "one")
	c2 := dial(t, url, "two")
	if err := c1.Call(ctx(t), "x.who", nil, nil); err != nil {
		t.Fatal(err)
	}
	sc1 := <-muClient
	if err := c2.Call(ctx(t), "x.who", nil, nil); err != nil {
		t.Fatal(err)
	}
	sc2 := <-muClient

	at := func(s, w, b string) rexsvr.Place { return rexsvr.Place{SessionID: s, WindowID: w, BlockID: b} }
	A := at("session:1", "window:1", "block:a")
	B := at("session:1", "window:1", "block:b")
	X := at("session:2", "window:2", "block:x")
	s.RecordFocus(sc1, A)
	s.RecordFocus(sc1, B)
	s.RecordFocus(sc2, X)

	all := func(rexsvr.Place) bool { return true }
	if p, _, ok := s.ReverseFocus(sc1, B, rexsvr.PlaceFilter{}, 0, all); !ok || p != A {
		t.Fatalf("client 1 reverse = %v %v, want %v", p, ok, A)
	}
	if p, _, ok := s.ReverseFocus(sc2, X, rexsvr.PlaceFilter{}, 0, all); ok {
		t.Fatalf("client 2 saw client 1's history: %v", p)
	}

	// A fresh client with the same principal and empty per-client history falls
	// back to the principal's focus history.
	c3 := dial(t, url, "three")
	if err := c3.Call(ctx(t), "x.who", nil, nil); err != nil {
		t.Fatal(err)
	}
	sc3 := <-muClient
	if p, _, ok := s.ReverseFocus(sc3, X, rexsvr.PlaceFilter{}, 0, all); !ok || p != B {
		t.Fatalf("fresh client principal fallback = %v %v, want %v", p, ok, B)
	}

	// Disconnect client 1 and reconnect with its reconnect_token.
	origID := c1.Welcome.Client.ID
	tok := c1.Welcome.Client.ReconnectToken
	c1.Close()
	waitGone(t, s, origID)

	ws, _, err := websocket.Dial(ctx(t), url+"/api/control", &websocket.DialOptions{Subprotocols: []string{rex.ControlProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	hello, _ := json.Marshal(rex.Hello{Type: "hello", APIRevision: rex.APIRevision, ReconnectToken: tok})
	if err := ws.Write(ctx(t), websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	var w rex.Welcome
	if err := json.Unmarshal(msg, &w); err != nil || !w.Client.Resumed || w.Client.ID != origID {
		t.Fatalf("resumed welcome = %+v (err=%v), want resumed=true id=%s", w.Client, err, origID)
	}
	// History under origID is still accessible after reconnect.
	resumedClient := &rexsvr.Client{ID: w.Client.ID}
	if p, _, ok := s.ReverseFocus(resumedClient, B, rexsvr.PlaceFilter{}, 0, all); !ok || p != A {
		t.Fatalf("after reconnect reverse = %v %v, want %v", p, ok, A)
	}
}

func dialControlWithToken(t *testing.T, url, tok string) (*websocket.Conn, rex.Welcome) {
	t.Helper()
	ws, _, err := websocket.Dial(ctx(t), url+"/api/control", &websocket.DialOptions{Subprotocols: []string{rex.ControlProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	hello, _ := json.Marshal(rex.Hello{Type: "hello", APIRevision: rex.APIRevision, ReconnectToken: tok})
	if err := ws.Write(ctx(t), websocket.MessageText, hello); err != nil {
		ws.CloseNow()
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		ws.CloseNow()
		t.Fatal(err)
	}
	var w rex.Welcome
	if err := json.Unmarshal(msg, &w); err != nil || w.Type != "welcome" {
		ws.CloseNow()
		t.Fatalf("welcome = %s (err=%v)", msg, err)
	}
	return ws, w
}

// Reconnect preserves declared actions (including an explicit empty clear),
// keeps undeclared clients undeclared, and refuses to resume a client ID until
// the previous connection's disconnect cleanup has finished.
func TestReconnectActionsAndDisconnectOrder(t *testing.T) {
	s, url := newServer(t)
	var mu sync.Mutex
	var blockID string
	disconnectStarted := make(chan struct{}, 1)
	releaseDisconnect := make(chan struct{})
	s.OnDisconnect = func(c *rexsvr.Client) {
		mu.Lock()
		target := blockID
		mu.Unlock()
		if c.ID == target {
			disconnectStarted <- struct{}{}
			<-releaseDisconnect
		}
	}
	s.Handle("x.set_actions", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		var req struct {
			Actions []map[string]any `json:"actions"`
		}
		if err := json.Unmarshal(p, &req); err != nil {
			return nil, err
		}
		c.SetActions(req.Actions)
		return nil, nil
	})
	s.Handle("x.get_actions", func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		acts, declared := c.ActionsState()
		return map[string]any{
			"declared":     declared,
			"has_declared": c.HasDeclaredActions(),
			"actions":      acts,
		}, nil
	})

	callWS := func(ws *websocket.Conn, id, method string, payload any) map[string]any {
		t.Helper()
		req := map[string]any{"type": "request", "id": id, "method": method}
		if payload != nil {
			req["payload"] = payload
		}
		b, _ := json.Marshal(req)
		if err := ws.Write(ctx(t), websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		for {
			_, msg, err := ws.Read(ctx(t))
			if err != nil {
				t.Fatal(err)
			}
			var resp struct {
				Type    string         `json:"type"`
				ID      string         `json:"id"`
				Payload map[string]any `json:"payload"`
				Error   any            `json:"error"`
			}
			if err := json.Unmarshal(msg, &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Type != "response" || resp.ID != id {
				continue
			}
			if resp.Error != nil {
				t.Fatalf("%s error: %v", method, resp.Error)
			}
			return resp.Payload
		}
	}

	// 1. Undeclared client stays undeclared across reconnect.
	cUndec := dial(t, url, "undec")
	undecID, undecTok := cUndec.Welcome.Client.ID, cUndec.Welcome.Client.ReconnectToken
	var st struct {
		Declared    bool `json:"declared"`
		HasDeclared bool `json:"has_declared"`
	}
	if err := cUndec.Call(ctx(t), "x.get_actions", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.Declared || st.HasDeclared {
		t.Fatalf("fresh client declared=%v has=%v, want false", st.Declared, st.HasDeclared)
	}
	if err := cUndec.Close(); err != nil {
		t.Fatal(err)
	}
	wsUndec, wUndec := dialControlWithToken(t, url, undecTok)
	defer wsUndec.CloseNow()
	if !wUndec.Client.Resumed || wUndec.Client.ID != undecID {
		t.Fatalf("undec resume = %+v, want resumed id %s", wUndec.Client, undecID)
	}
	got := callWS(wsUndec, "1", "x.get_actions", nil)
	if got["declared"] != false || got["has_declared"] != false {
		t.Fatalf("undec after reconnect = %v", got)
	}
	wsUndec.Close(websocket.StatusNormalClosure, "")

	// 2. Declared actions survive reconnect, and disconnect cleanup finishes before resume.
	c1 := dial(t, url, "act")
	origID, tok1 := c1.Welcome.Client.ID, c1.Welcome.Client.ReconnectToken
	if err := c1.Call(ctx(t), "x.set_actions", map[string]any{
		"actions": []map[string]any{{"id": "app.save", "title": "Save"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	blockID = origID
	mu.Unlock()

	closeDone := make(chan error, 1)
	go func() { closeDone <- c1.Close() }()

	select {
	case <-disconnectStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("OnDisconnect never started")
	}

	// While OnDisconnect is still running, reconnecting with tok1 must NOT resume origID.
	wsEarly, wEarly := dialControlWithToken(t, url, tok1)
	wsEarly.Close(websocket.StatusNormalClosure, "")
	if wEarly.Client.Resumed || wEarly.Client.ID == origID {
		t.Fatalf("resumed before OnDisconnect completed: %+v", wEarly.Client)
	}

	// Unblock OnDisconnect and wait for graceful close to finish.
	mu.Lock()
	blockID = ""
	mu.Unlock()
	close(releaseDisconnect)
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("c1.Close did not finish")
	}

	// Now tok1 must resume origID with its declared actions intact.
	ws2, w2 := dialControlWithToken(t, url, tok1)
	if !w2.Client.Resumed || w2.Client.ID != origID {
		ws2.CloseNow()
		t.Fatalf("after disconnect resume = %+v, want resumed id %s", w2.Client, origID)
	}
	got = callWS(ws2, "2", "x.get_actions", nil)
	acts, _ := got["actions"].([]any)
	if got["declared"] != true || got["has_declared"] != true || len(acts) != 1 {
		ws2.CloseNow()
		t.Fatalf("restored actions = %v", got)
	}

	// 3. Clearing actions with an empty slice preserves declared=true with 0 actions across reconnect.
	callWS(ws2, "3", "x.set_actions", map[string]any{"actions": []map[string]any{}})
	tok2 := w2.Client.ReconnectToken
	ws2.Close(websocket.StatusNormalClosure, "")

	ws3, w3 := dialControlWithToken(t, url, tok2)
	defer ws3.CloseNow()
	if !w3.Client.Resumed || w3.Client.ID != origID {
		t.Fatalf("after clear resume = %+v, want resumed id %s", w3.Client, origID)
	}
	got = callWS(ws3, "4", "x.get_actions", nil)
	acts, _ = got["actions"].([]any)
	if got["declared"] != true || got["has_declared"] != true || len(acts) != 0 {
		t.Fatalf("cleared actions after reconnect = %v", got)
	}
}

func TestDisconnectDoesNotCallOnDetach(t *testing.T) {
	s, url := newServer(t)
	var mu sync.Mutex
	var detaches []string
	var disconnects []string
	s.OnDetach = func(c *rexsvr.Client, sessionID string) {
		mu.Lock()
		detaches = append(detaches, c.ID+":"+sessionID)
		mu.Unlock()
	}
	s.OnDisconnect = func(c *rexsvr.Client) {
		mu.Lock()
		disconnects = append(disconnects, c.ID)
		mu.Unlock()
	}

	a := dial(t, url, "detach")
	if err := a.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	b := dial(t, url, "disconnect")
	if err := b.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	waitGone(t, s, b.Welcome.Client.ID)

	mu.Lock()
	defer mu.Unlock()
	if len(detaches) != 1 || detaches[0] != a.Welcome.Client.ID+":"+sid {
		t.Fatalf("OnDetach calls = %v, want only explicit detach from %s", detaches, a.Welcome.Client.ID)
	}
	if len(disconnects) != 1 || disconnects[0] != b.Welcome.Client.ID {
		t.Fatalf("OnDisconnect calls = %v, want [%s]", disconnects, b.Welcome.Client.ID)
	}
}
