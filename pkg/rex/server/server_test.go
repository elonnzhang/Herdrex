package server_test

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

const sid = "session:test"

// newServer has session.attach, session.attach_all, a "poke" method that
// sends a session event while it runs, and a terminal data source.
func newServer(t *testing.T) (*rexsvr.Server, string) {
	s := rexsvr.New()
	s.Handle("session.attach", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		s.Attach(c, sid)
		return map[string]any{"client_id": c.ID}, nil
	})
	s.Handle("session.attach_all", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		var a struct {
			EventScope string `json:"event_scope"`
		}
		json.Unmarshal(p, &a)
		return map[string]any{"sessions": []any{}}, s.AttachAll(c, a.EventScope)
	})
	s.Handle("poke", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		s.SessionEvent(sid, "session_view_changed", map[string]any{"revision": 2})
		s.SessionEvent(sid, "block_event", map[string]any{"block_id": "block:b", "name": "bell", "payload": map[string]any{}})
		return nil, nil
	})
	s.Handle("fail", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		return nil, errors.New("plain")
	})
	s.Handle("huge", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		return map[string]any{"x": strings.Repeat("a", rex.MaxMessageBytes)}, nil
	})
	s.Data = func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		if r.DataRefID != "terminal" {
			return nil, rex.NewError(rex.CodeNotFound, "no data source", 404)
		}
		return func(ctx context.Context, st *rexsvr.DataStream) {
			st.Send(ctx, termstream.BlankSnapshot)
			st.Send(ctx, termstream.Resize(st.Nonce, 80, 24, 8, 16, st.Client.ID))
			st.Send(ctx, []byte("hi"))
			st.Send(ctx, termstream.ChildExited(st.Nonce, 0))
			st.Close(rex.CloseBlockClosed, "block closed")
		}, nil
	}
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	return s, hs.URL
}

func dial(t *testing.T, url, label string) *client.Conn {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, url, &client.Options{Kind: "cli", Label: label})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

// next waits for the next event, skipping the types in skip.
func next(t *testing.T, c *client.Conn, skip ...string) client.Event {
	t.Helper()
	for {
		select {
		case e, ok := <-c.Events():
			if !ok {
				t.Fatalf("events ended: %v", c.Err())
			}
			if !contains(skip, e.Type) {
				return e
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no event")
		}
	}
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

// eventName is the type of an event, or of the session event inside it.
func eventName(e client.Event) string {
	if e.Type != "session_event" {
		return e.Type
	}
	var se rex.SessionEvent
	json.Unmarshal(e.Payload, &se)
	return se.Event.Type
}

func TestWelcome(t *testing.T) {
	_, url := newServer(t)
	c := dial(t, url, "")
	w := c.Welcome
	if !strings.HasPrefix(w.Client.ID, "client:") || w.APIRevision != rex.APIRevision || w.APIMinRevision != rex.APIMinRevision ||
		w.Limits.MaxMessageBytes != rex.MaxMessageBytes || len(w.Client.ReconnectToken) != 22 {
		t.Fatalf("welcome = %+v", w)
	}
}

func TestWelcomeNegotiatesRevision(t *testing.T) {
	_, url := newServer(t)
	for _, test := range []struct {
		name   string
		hello  string
		accept int // the revision agreed, or 0 for a refusal
	}{
		{"Rex 1.0.1", `{"type":"hello","api_revision":31}`, 31},
		{"Rex 1.1.0-preview.2", `{"type":"hello","api_revision":64}`, 64},
		{"Rex 1.1.0-preview.4", `{"type":"hello","api_revision":69}`, 69},
		{"newer client", `{"type":"hello","api_revision":75,"api_min_revision":0}`, 69},
		{"preview client", `{"type":"hello","api_revision":18,"api_min_revision":0}`, 18},
		{"client newer than the server can go", `{"type":"hello","api_revision":75,"api_min_revision":70}`, 0},
		{"older client", `{"type":"hello","api_revision":6}`, 0},
		{"missing revisions", `{"type":"hello"}`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, _, err := websocket.Dial(ctx(t), url+"/api/control", &websocket.DialOptions{Subprotocols: []string{rex.ControlProtocol}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			if err := conn.Write(ctx(t), websocket.MessageText, []byte(test.hello)); err != nil {
				t.Fatal(err)
			}
			_, message, err := conn.Read(ctx(t))
			if test.accept == 0 {
				if closeErr, ok := errors.AsType[websocket.CloseError](err); !ok || closeErr.Code != websocket.StatusPolicyViolation || !strings.HasPrefix(closeErr.Reason, "no common API revision:") {
					t.Fatalf("read error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var welcome rex.Welcome
			if err := json.Unmarshal(message, &welcome); err != nil || welcome.Type != "welcome" || welcome.APIRevision != test.accept || welcome.APIServerRevision != rex.APIRevision {
				t.Fatalf("welcome type = %s, revision = %d, server revision = %d, decode error = %v", welcome.Type, welcome.APIRevision, welcome.APIServerRevision, err)
			}
		})
	}
}

// A method a revision lacks fails with revision_too_low on a connection at
// that revision, in the real server's words, and works from its revision on.
func TestRevisionTooLow(t *testing.T) {
	s, url := newServer(t)
	s.HandleSince("x.new", 20, func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		return map[string]any{"revision": c.Revision()}, nil
	})
	old, err := client.Dial(ctx(t), url, &client.Options{APIRevision: 19})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var re *rex.Error
	err = old.Call(ctx(t), "x.new", nil, nil)
	want := `method "x.new" needs API revision 20, but this connection uses revision 19 (the server supports 7 to 69)`
	if !errors.As(err, &re) || re.Code != rex.CodeRevisionTooLow || re.Message != want || re.Status != 400 {
		t.Fatalf("at 19: %v", err)
	}
	var r struct{ Revision int }
	if err := dial(t, url, "").Call(ctx(t), "x.new", nil, &r); err != nil || r.Revision != rex.APIRevision {
		t.Fatalf("at %d: %v %+v", rex.APIRevision, err, r)
	}
}

func TestErrors(t *testing.T) {
	_, url := newServer(t)
	c := dial(t, url, "")
	var re *rex.Error
	if err := c.Call(ctx(t), "no.such", nil, nil); !errors.As(err, &re) || re.Code != rex.CodeMethodNotFound || re.Status != 404 {
		t.Fatalf("unknown method: %v", err)
	}
	if err := c.Call(ctx(t), "fail", nil, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict {
		t.Fatalf("plain error: %v", err)
	}
	if err := c.Call(ctx(t), "huge", nil, nil); !errors.As(err, &re) || re.Code != rex.CodeTooLarge {
		t.Fatalf("huge result: %v", err)
	}
	r, err := c.Do(ctx(t), "poke", nil)
	if err != nil || r.Error != nil || string(r.Payload) != "{}" {
		t.Fatalf("nil result = %+v %v", r, err)
	}
}

// TestSeq checks the seq rules: events count from 1 per connection, and a
// response's seq is the last event queued before the request started, so
// the events its handler sends come after it.
func TestSeq(t *testing.T) {
	_, url := newServer(t)
	c := dial(t, url, "")
	r, err := c.Do(ctx(t), "session.attach", nil)
	if err != nil || r.Seq != 0 {
		t.Fatalf("attach = %+v %v", r, err)
	}
	if e := next(t, c); e.Seq != 1 || eventName(e) != "client_connected" {
		t.Fatalf("event = %d %s", e.Seq, eventName(e))
	}
	r, err = c.Do(ctx(t), "poke", nil)
	if err != nil || r.Seq != 1 {
		t.Fatalf("poke = %+v %v", r, err)
	}
	for _, want := range []string{"session_view_changed", "block_event"} {
		if e := next(t, c); e.Seq <= r.Seq || eventName(e) != want {
			t.Fatalf("event %d %s, want %s after seq %d", e.Seq, eventName(e), want, r.Seq)
		}
	}
}

func TestScopes(t *testing.T) {
	_, url := newServer(t)
	sess, all, none := dial(t, url, "sess"), dial(t, url, "all"), dial(t, url, "none")
	if err := sess.Call(ctx(t), "session.attach_all", map[string]any{"event_scope": "session"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := all.Call(ctx(t), "session.attach_all", map[string]any{"event_scope": "all"}, nil); err != nil {
		t.Fatal(err)
	}
	var re *rex.Error
	if err := none.Call(ctx(t), "session.attach_all", map[string]any{"event_scope": "x"}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("bad scope: %v", err)
	}
	if err := none.Call(ctx(t), "poke", nil, nil); err != nil {
		t.Fatal(err)
	}
	if e := next(t, sess); eventName(e) != "session_view_changed" {
		t.Fatalf("session scope got %s", eventName(e))
	}
	if e := next(t, all); eventName(e) != "session_view_changed" {
		t.Fatalf("all scope got %s", eventName(e))
	}
	if e := next(t, all); eventName(e) != "block_event" {
		t.Fatalf("all scope got %s", eventName(e))
	}
	// A new client is announced to the "all" client only; then each of the
	// other two must see its own next event, not the block_event.
	late := dial(t, url, "late")
	if e := next(t, all); e.Type != "client_joined" {
		t.Fatalf("all scope got %s", e.Type)
	}
	late.Close()
	if e := next(t, all); e.Type != "client_left" {
		t.Fatalf("all scope got %s", e.Type)
	}
	if err := none.Call(ctx(t), "poke", nil, nil); err != nil {
		t.Fatal(err)
	}
	if e := next(t, sess); eventName(e) != "session_view_changed" {
		t.Fatalf("session scope got %s", eventName(e))
	}
	select {
	case e := <-none.Events():
		t.Fatalf("unattached client got %s", eventName(e))
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClients(t *testing.T) {
	_, url := newServer(t)
	a, b := dial(t, url, "a"), dial(t, url, "b")
	if err := b.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Call(ctx(t), "client.set_label", map[string]any{"label": "renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	var l struct {
		Clients []struct {
			ClientID   string         `json:"client_id"`
			Info       map[string]any `json:"info"`
			SessionIDs []string       `json:"session_ids"`
		} `json:"clients"`
	}
	if err := a.Call(ctx(t), "client.list", nil, &l); err != nil {
		t.Fatal(err)
	}
	if len(l.Clients) != 2 || l.Clients[0].Info["label"] != "renamed" || l.Clients[1].SessionIDs[0] != sid {
		t.Fatalf("client.list = %+v", l)
	}
	if err := a.Call(ctx(t), "client.list", map[string]any{"session_id": sid}, &l); err != nil || len(l.Clients) != 1 {
		t.Fatalf("client.list session = %+v %v", l, err)
	}
	var w struct {
		Principal map[string]any `json:"principal"`
	}
	if err := a.Call(ctx(t), "server.whoami", nil, &w); err != nil || w.Principal["kind"] != "anonymous" {
		t.Fatalf("whoami = %+v %v", w, err)
	}
	// b got client_connected when it attached; detaching ends the attachment.
	if err := b.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	if e := next(t, b); eventName(e) != "client_connected" {
		t.Fatalf("got %s", eventName(e))
	}
	if err := a.Call(ctx(t), "client.list", map[string]any{"session_id": sid}, &l); err != nil || len(l.Clients) != 0 {
		t.Fatalf("client.list after detach = %+v %v", l, err)
	}
}

func TestTerminal(t *testing.T) {
	_, url := newServer(t)
	c := dial(t, url, "")
	var re *rex.Error
	if _, err := c.Terminal(ctx(t), sid, "block:b"); !errors.As(err, &re) || re.Code != rex.CodeConflict {
		t.Fatalf("unattached data.connect: %v", err)
	}
	if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	st, err := c.Terminal(ctx(t), sid, "block:b")
	if err != nil {
		t.Fatal(err)
	}
	if st.Nonce == 0 || st.KeepMillis != 60000 {
		t.Fatalf("welcome nonce %d keep %d", st.Nonce, st.KeepMillis)
	}
	var kinds []string
	var output []byte
	for {
		parts, err := st.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok {
			if ce.Code != rex.CloseBlockClosed {
				t.Fatalf("closed with %v", ce)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			if p.Type != "" {
				kinds = append(kinds, p.Type)
			} else {
				output = append(output, p.Output...)
			}
		}
	}
	if strings.Join(kinds, ",") != "resize,child_exited" || string(output) != string(termstream.BlankSnapshot)+"hi" {
		t.Fatalf("messages %v, output %q", kinds, output)
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	err = c.Call(ctx(t), "data.connect", map[string]any{"session_id": sid, "block_id": "block:b", "data_ref_id": "other"}, &tk)
	if !errors.As(err, &re) || re.Code != rex.CodeNotFound {
		t.Fatalf("unknown data source: %v", err)
	}
}

// TestPrincipalTransport checks how server.whoami shows a caller on TCP and
// on a Unix socket, which has no network address.
func TestPrincipalTransport(t *testing.T) {
	_, tcpURL := newServer(t)
	dir, err := os.MkdirTemp("/tmp", "hxs") // t.TempDir is too long for a socket path on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "rex.sock"))
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: rexsvr.New()}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })

	for _, tc := range []struct {
		url, transport string
		remote         bool
	}{
		{tcpURL, "tcp", true},
		{"unix://" + ln.Addr().String(), "unix", false},
	} {
		var w struct {
			Principal map[string]any `json:"principal"`
		}
		if err := dial(t, tc.url, "").Call(ctx(t), "server.whoami", nil, &w); err != nil {
			t.Fatal(err)
		}
		_, remote := w.Principal["remote_addr"]
		if w.Principal["kind"] != "anonymous" || w.Principal["transport"] != tc.transport || remote != tc.remote {
			t.Errorf("%s: principal %v, want an anonymous %s caller, remote_addr %v", tc.url, w.Principal, tc.transport, tc.remote)
		}
	}
}

// handshake opens a WebSocket on path at addr, sending host as Host and,
// when not empty, origin as Origin, and returns the response status.
func handshake(t *testing.T, network, addr, path, sub, host, origin string) int {
	t.Helper()
	conn, err := net.DialTimeout(network, addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(make([]byte, 16)) + "\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: " + sub + "\r\n"
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	if _, err := conn.Write([]byte(req + "\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestRebindingHost checks that a browser handshake, one with Origin, is
// refused unless Host names an IP address or localhost: a page whose name
// rebinds to this machine sends its own name in both. Native clients send no
// Origin, and a Unix socket's callers may send any Host.
func TestRebindingHost(t *testing.T) {
	_, url := newServer(t)
	addr := strings.TrimPrefix(url, "http://")
	_, port, _ := net.SplitHostPort(addr)
	evil := "evil.example:" + port
	for _, tc := range []struct {
		name, path, sub, host, origin string
		want                          int
	}{
		{"control, rebound name", "/api/control", rex.ControlProtocol, evil, "http://" + evil, http.StatusForbidden},
		{"data, rebound name", "/api/data", rex.DataProtocol, evil, "http://" + evil, http.StatusForbidden},
		{"control, name without Origin", "/api/control", rex.ControlProtocol, evil, "", http.StatusSwitchingProtocols},
		{"control, IP without Origin", "/api/control", rex.ControlProtocol, addr, "", http.StatusSwitchingProtocols},
		{"control, IP", "/api/control", rex.ControlProtocol, addr, "http://" + addr, http.StatusSwitchingProtocols},
		{"data, IP", "/api/data", rex.DataProtocol, addr, "http://" + addr, http.StatusSwitchingProtocols},
		{"control, IPv6", "/api/control", rex.ControlProtocol, "[::1]:" + port, "http://[::1]:" + port, http.StatusSwitchingProtocols},
		{"control, localhost", "/api/control", rex.ControlProtocol, "localhost:" + port, "http://localhost:" + port, http.StatusSwitchingProtocols},
		{"control, a localhost name", "/api/control", rex.ControlProtocol, "rex.localhost:" + port, "http://rex.localhost:" + port, http.StatusSwitchingProtocols},
		{"control, localhost lookalike", "/api/control", rex.ControlProtocol, "evillocalhost:" + port, "http://evillocalhost:" + port, http.StatusForbidden},
	} {
		if got := handshake(t, "tcp", addr, tc.path, tc.sub, tc.host, tc.origin); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}

	dir, err := os.MkdirTemp("/tmp", "hxs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "rex.sock"))
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: rexsvr.New()}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	if got := handshake(t, "unix", ln.Addr().String(), "/api/control", rex.ControlProtocol, evil, "http://"+evil); got != http.StatusSwitchingProtocols {
		t.Errorf("Unix socket, rebound name: %d, want %d", got, http.StatusSwitchingProtocols)
	}
}

func TestDownloadTicketAndLLMsTxt(t *testing.T) {
	s, url := newServer(t)
	catalog := []byte(`{"methods":[{"name":"help.all","description":"List all"},{"name":"unregistered.method","description":"Hidden"}],"block_types":[{"creator":"com.example.x","flavors":["com.example.x.a"],"methods":[{"name":"m1","description":"Registered"},{"name":"m2","description":"Unregistered"}]}]}`)
	if err := s.SetHelp(catalog); err != nil {
		t.Fatal(err)
	}
	s.Handle("com.example.x.m1", func(context.Context, *rexsvr.Client, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("dl", func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		tk, ttl, err := s.DownloadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.DataStream) {
			st.Send(ctx, []byte("hello world"))
			st.Close(rex.CloseNormal, "")
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})

	// /llms.txt reflects only registered methods.
	resp, err := http.Get(url + "/llms.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(rawBody)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "help.all") || strings.Contains(body, "unregistered.method") ||
		!strings.Contains(body, "com.example.x.m1") || strings.Contains(body, "com.example.x.m2") {
		t.Fatalf("/llms.txt (%d): %s", resp.StatusCode, body)
	}

	// DownloadTicket streams bytes over rex.data.bytes.v1.
	c := dial(t, url, "")
	var w struct {
		Principal map[string]any `json:"principal"`
		Account   string         `json:"account"`
	}
	if err := c.Call(ctx(t), "server.whoami", nil, &w); err != nil || w.Principal["kind"] != "anonymous" || w.Account == "" {
		t.Fatalf("whoami = %+v %v", w, err)
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(ctx(t), "dl", nil, &tk); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ticket %q: %v", tk.Ticket, err)
	}
	conn := dialData(t, url, rex.DataBytesProtocol, raw)
	_, data, err := conn.Read(ctx(t))
	if err != nil || string(data) != "hello world" {
		t.Fatalf("download read = %q %v", data, err)
	}
}

// client.perform runs asynchronously (like client.reply) with a 35s context
// timeout so self-perform and mutual perform between two clients never deadlock.
func TestClientPerformNonDeadlockAndTimeout(t *testing.T) {
	s, url := newServer(t)

	var mu sync.Mutex
	pending := map[string]chan map[string]any{}
	var performDeadlines []time.Duration
	var normalDeadlines []time.Duration

	s.Handle("x.normal", func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		if dl, ok := ctx.Deadline(); ok {
			mu.Lock()
			normalDeadlines = append(normalDeadlines, time.Until(dl))
			mu.Unlock()
		}
		return map[string]any{"ok": true}, nil
	})
	s.Handle("client.perform", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		if dl, ok := ctx.Deadline(); ok {
			mu.Lock()
			performDeadlines = append(performDeadlines, time.Until(dl))
			mu.Unlock()
		}
		var req struct {
			ClientID string `json:"client_id"`
			CallID   string `json:"call_id"`
		}
		if err := json.Unmarshal(p, &req); err != nil {
			return nil, err
		}
		var target *rexsvr.Client
		for _, cl := range s.Clients() {
			if cl.ID == req.ClientID {
				target = cl
				break
			}
		}
		if target == nil {
			return nil, rex.NewError(rex.CodeNotFound, "no target", 404)
		}
		ch := make(chan map[string]any, 1)
		mu.Lock()
		pending[req.CallID] = ch
		mu.Unlock()
		target.SendEvent("client_perform", map[string]any{"call_id": req.CallID, "from": c.ID})
		select {
		case res := <-ch:
			return res, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	s.Handle("client.reply", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		var req struct {
			CallID string         `json:"call_id"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(p, &req); err != nil {
			return nil, err
		}
		mu.Lock()
		ch := pending[req.CallID]
		delete(pending, req.CallID)
		mu.Unlock()
		if ch != nil {
			ch <- req.Result
		}
		return map[string]any{}, nil
	})

	a := dial(t, url, "a")
	b := dial(t, url, "b")

	if err := a.Call(ctx(t), "x.normal", nil, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Self-perform: A performs on A, replies to itself concurrently.
	selfDone := make(chan error, 1)
	go func() {
		ev := next(t, a)
		if ev.Type != "client_perform" {
			selfDone <- errors.New("unexpected event " + ev.Type)
			return
		}
		var body struct {
			CallID string `json:"call_id"`
		}
		json.Unmarshal(ev.Payload, &body)
		selfDone <- a.Call(ctx(t), "client.reply", map[string]any{
			"call_id": body.CallID,
			"result":  map[string]any{"echo": "self"},
		}, nil)
	}()
	var selfRes map[string]any
	if err := a.Call(ctx(t), "client.perform", map[string]any{
		"client_id": a.Welcome.Client.ID,
		"call_id":   "call-self",
	}, &selfRes); err != nil {
		t.Fatalf("self-perform: %v", err)
	}
	if err := <-selfDone; err != nil {
		t.Fatalf("self-reply: %v", err)
	}
	if selfRes["echo"] != "self" {
		t.Fatalf("self-perform result = %v", selfRes)
	}

	// 2. Mutual perform: A -> B and B -> A simultaneously.
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		var res map[string]any
		if err := a.Call(ctx(t), "client.perform", map[string]any{
			"client_id": b.Welcome.Client.ID,
			"call_id":   "call-a-to-b",
		}, &res); err != nil {
			errCh <- err
			return
		}
		if res["by"] != "b" {
			errCh <- errors.New("wrong reply to A")
		}
	}()
	go func() {
		defer wg.Done()
		var res map[string]any
		if err := b.Call(ctx(t), "client.perform", map[string]any{
			"client_id": a.Welcome.Client.ID,
			"call_id":   "call-b-to-a",
		}, &res); err != nil {
			errCh <- err
			return
		}
		if res["by"] != "a" {
			errCh <- errors.New("wrong reply to B")
		}
	}()

	// Wait until BOTH client_perform events have arrived before either replies,
	// guaranteeing both client.perform calls are in-flight at the same time.
	evA := next(t, a)
	evB := next(t, b)
	var bodyA, bodyB struct {
		CallID string `json:"call_id"`
	}
	json.Unmarshal(evA.Payload, &bodyA)
	json.Unmarshal(evB.Payload, &bodyB)
	if err := a.Call(ctx(t), "client.reply", map[string]any{
		"call_id": bodyA.CallID, "result": map[string]any{"by": "a"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Call(ctx(t), "client.reply", map[string]any{
		"call_id": bodyB.CallID, "result": map[string]any{"by": "b"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(normalDeadlines) == 0 || normalDeadlines[0] > 16*time.Second {
		t.Fatalf("normal method timeout = %v, want <= 16s", normalDeadlines)
	}
	if len(performDeadlines) == 0 || performDeadlines[0] < 30*time.Second {
		t.Fatalf("client.perform timeout = %v, want >= 30s (35s)", performDeadlines)
	}
}

// TestControlCompression verifies that /api/control negotiates RFC 7692
// permessage-deflate with no context takeover when offered (as Rex.app's
// URLSessionWebSocketTask and the Rex CLI do), compressing large control
// responses like block_creator.list well below 64 KiB on the wire, while
// remaining interoperable with clients that do not offer compression.
func TestControlCompression(t *testing.T) {
	var termCreator, viewerCreator api.Creator
	if err := json.Unmarshal(api.TerminalCreatorJSON, &termCreator); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(api.ViewerCreatorJSON, &viewerCreator); err != nil {
		t.Fatal(err)
	}

	s, srvURL := newServer(t)
	s.Handle("block_creator.list", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		return &api.BlockCreatorListResult{
			Creators: []api.Creator{termCreator, viewerCreator},
		}, nil
	})

	u, err := url.Parse(srvURL)
	if err != nil {
		t.Fatal(err)
	}

	// Raw handshake cases matching Rex.app (CFNetwork) and Rex CLI (coder/websocket).
	for _, tc := range []struct {
		name   string
		offer  string
		wantEx string
	}{
		{
			name:   "cfnetwork_offer",
			offer:  "permessage-deflate",
			wantEx: "permessage-deflate; client_no_context_takeover; server_no_context_takeover",
		},
		{
			name:   "no_context_takeover_offer",
			offer:  "permessage-deflate; client_no_context_takeover; server_no_context_takeover",
			wantEx: "permessage-deflate; client_no_context_takeover; server_no_context_takeover",
		},
		{
			name:   "no_compression_offer",
			offer:  "",
			wantEx: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawConn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer rawConn.Close()
			rawConn.SetDeadline(time.Now().Add(5 * time.Second))

			req := "GET /api/control HTTP/1.1\r\n" +
				"Host: " + u.Host + "\r\n" +
				"Upgrade: websocket\r\n" +
				"Connection: Upgrade\r\n" +
				"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
				"Sec-WebSocket-Version: 13\r\n" +
				"Sec-WebSocket-Protocol: " + rex.ControlProtocol + "\r\n"
			if tc.offer != "" {
				req += "Sec-WebSocket-Extensions: " + tc.offer + "\r\n"
			}
			req += "\r\n"
			if _, err := io.WriteString(rawConn, req); err != nil {
				t.Fatal(err)
			}

			br := bufio.NewReader(rawConn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}
			if got := resp.Header.Get("Sec-WebSocket-Extensions"); got != tc.wantEx {
				t.Fatalf("Sec-WebSocket-Extensions = %q, want %q", got, tc.wantEx)
			}

			writeMaskedText := func(payload []byte) {
				t.Helper()
				var hdr []byte
				hdr = append(hdr, 0x81) // FIN + text
				n := len(payload)
				switch {
				case n < 126:
					hdr = append(hdr, 0x80|byte(n))
				case n < 65536:
					hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
				default:
					var b [8]byte
					binary.BigEndian.PutUint64(b[:], uint64(n))
					hdr = append(hdr, 0x80|127)
					hdr = append(hdr, b[:]...)
				}
				mask := [4]byte{0x12, 0x34, 0x56, 0x78}
				hdr = append(hdr, mask[:]...)
				masked := make([]byte, n)
				for i, c := range payload {
					masked[i] = c ^ mask[i%4]
				}
				if _, err := rawConn.Write(append(hdr, masked...)); err != nil {
					t.Fatal(err)
				}
			}

			readMessage := func() (rsv1 bool, wire []byte) {
				t.Helper()
				for i := 0; ; i++ {
					var h [2]byte
					if _, err := io.ReadFull(br, h[:]); err != nil {
						t.Fatal(err)
					}
					fin := h[0]&0x80 != 0
					if i == 0 {
						rsv1 = h[0]&0x40 != 0
					}
					ln := uint64(h[1] & 0x7f)
					switch ln {
					case 126:
						var b [2]byte
						if _, err := io.ReadFull(br, b[:]); err != nil {
							t.Fatal(err)
						}
						ln = uint64(binary.BigEndian.Uint16(b[:]))
					case 127:
						var b [8]byte
						if _, err := io.ReadFull(br, b[:]); err != nil {
							t.Fatal(err)
						}
						ln = binary.BigEndian.Uint64(b[:])
					}
					part := make([]byte, ln)
					if _, err := io.ReadFull(br, part); err != nil {
						t.Fatal(err)
					}
					wire = append(wire, part...)
					if fin {
						return rsv1, wire
					}
				}
			}

			writeMaskedText([]byte(`{"type":"hello","api_revision":64,"api_min_revision":64,"client":{"name":"test"}}`))
			_, welcomeWire := readMessage()
			if !bytes.Contains(welcomeWire, []byte(`"type":"welcome"`)) {
				t.Fatalf("expected welcome message, got %q", welcomeWire)
			}

			writeMaskedText([]byte(`{"type":"request","id":"r1","method":"block_creator.list"}`))
			rsv1, wire := readMessage()

			plain := wire
			if tc.wantEx != "" {
				if !rsv1 {
					t.Fatalf("expected compressed frame (RSV1=1) for large block_creator.list response")
				}
				const cfNetworkWireLimit = 64 << 10
				if len(wire) > cfNetworkWireLimit {
					t.Fatalf("compressed block_creator.list wire length = %d, exceeds %d bytes", len(wire), cfNetworkWireLimit)
				}
				// Append the RFC 7692 sync-flush tail plus a final empty stored
				// deflate block so flate.NewReader ends with io.EOF.
				fr := flate.NewReader(io.MultiReader(bytes.NewReader(wire), strings.NewReader("\x00\x00\xff\xff\x01\x00\x00\xff\xff")))
				plain, err = io.ReadAll(fr)
				fr.Close()
				if err != nil {
					t.Fatalf("inflate response: %v", err)
				}
			} else if rsv1 {
				t.Fatalf("unexpected compressed frame (RSV1=1) when compression was not offered")
			}

			if len(plain) <= 64<<10 {
				t.Fatalf("test fixture uncompressed size = %d, want > 65536 to exercise the 64 KiB boundary", len(plain))
			}
			var env struct {
				Type    string                     `json:"type"`
				ID      string                     `json:"id"`
				Payload api.BlockCreatorListResult `json:"payload"`
			}
			if err := json.Unmarshal(plain, &env); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if env.Type != "response" || env.ID != "r1" || len(env.Payload.Creators) != 2 {
				t.Fatalf("unexpected response: type=%q id=%q creators=%d", env.Type, env.ID, len(env.Payload.Creators))
			}
			if env.Payload.Creators[0].Name != rex.TerminalCreator || env.Payload.Creators[1].Name != rex.ViewerCreator {
				t.Fatalf("creators = [%q, %q], want [%q, %q]", env.Payload.Creators[0].Name, env.Payload.Creators[1].Name, rex.TerminalCreator, rex.ViewerCreator)
			}
		})
	}

	// Verify coder/websocket client with CompressionNoContextTakeover works end-to-end.
	ws, resp, err := websocket.Dial(ctx(t), "ws"+strings.TrimPrefix(srvURL, "http")+"/api/control", &websocket.DialOptions{
		Subprotocols:    []string{rex.ControlProtocol},
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(rex.MaxMessageBytes)
	if got := resp.Header.Get("Sec-WebSocket-Extensions"); got != "permessage-deflate; client_no_context_takeover; server_no_context_takeover" {
		t.Fatalf("dial Sec-WebSocket-Extensions = %q", got)
	}
	if err := ws.Write(ctx(t), websocket.MessageText, []byte(`{"type":"hello","api_revision":64,"api_min_revision":64}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.Read(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx(t), websocket.MessageText, []byte(`{"type":"request","id":"r2","method":"block_creator.list"}`)); err != nil {
		t.Fatal(err)
	}
	_, data, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= 64<<10 {
		t.Fatalf("uncompressed length = %d, want > 65536", len(data))
	}
}
