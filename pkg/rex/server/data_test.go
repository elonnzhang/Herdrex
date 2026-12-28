package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

const liveStreamSID = "session:live"

// liveStreamCtx bounds one test's calls.
func liveStreamCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// liveStreamServer serves session.attach and a "reserve" method that mints the
// upload ticket for serve.
func liveStreamServer(t *testing.T, serve func(context.Context, *UploadStream)) (*Server, string) {
	t.Helper()
	s := New()
	s.Handle("session.attach", func(ctx context.Context, c *Client, _ json.RawMessage) (any, error) {
		s.Attach(c, liveStreamSID)
		return map[string]any{"client_id": c.ID}, nil
	})
	s.Handle("reserve", func(ctx context.Context, c *Client, _ json.RawMessage) (any, error) {
		ticket, ttl, err := s.UploadTicketSession(c, liveStreamSID, rex.DataBytesProtocol, serve)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": ticket, "expires_in_ms": ttl}, nil
	})
	return finishLiveStreamServer(t, s)
}

func finishLiveStreamServer(t *testing.T, s *Server) (*Server, string) {
	t.Helper()
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	t.Cleanup(s.Close)
	return s, hs.URL
}

// liveStreamClient attaches and reserves a ticket.
func liveStreamClient(t *testing.T, ctx context.Context, url string) (*client.Conn, [16]byte) {
	t.Helper()
	c, err := client.Dial(ctx, url, &client.Options{Kind: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Call(ctx, "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(ctx, "reserve", nil, &tk); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ticket %q: %v", tk.Ticket, err)
	}
	return c, [16]byte(raw)
}

// liveStreamData redeems the ticket and returns the stream after its WELCOME.
func liveStreamData(t *testing.T, ctx context.Context, url string, ticket [16]byte) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws"+url[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataBytesProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	if err := conn.Write(ctx, websocket.MessageBinary, termstream.Hello(ticket)); err != nil {
		t.Fatal(err)
	}
	typ, msg, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("handshake: %v %v", typ, err)
	}
	if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatalf("handshake answer %x", msg)
	}
	return conn
}

// An upload that cannot resume ends when its session is detached, the server
// closes, or its control connection goes: its handler's context is canceled,
// so a stalled client cannot hold the stream forever.
func TestUploadStreamEndsOnDetachOrClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, s *Server, c *client.Conn)
	}{
		{"detach", func(t *testing.T, s *Server, c *client.Conn) {
			if err := c.Call(liveStreamCtx(t), "session.detach", map[string]any{"session_id": liveStreamSID}, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"close", func(_ *testing.T, s *Server, _ *client.Conn) { s.Close() }},
		{"control close", func(t *testing.T, _ *Server, c *client.Conn) {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := liveStreamCtx(t)
			started := make(chan struct{})
			ended := make(chan error, 1)
			s, url := liveStreamServer(t, func(ctx context.Context, st *UploadStream) {
				close(started)
				_, err := st.Read(ctx)
				ended <- err
			})
			c, ticket := liveStreamClient(t, ctx, url)
			liveStreamData(t, ctx, url, ticket)
			<-started

			tc.end(t, s, c)
			select {
			case err := <-ended:
				if err == nil {
					t.Fatal("the upload ended without an error")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the upload kept running")
			}
		})
	}
}

// A handler that returns without closing ends the stream with a close frame
// that says it ended unexpectedly, not by dropping the TCP connection.
func TestUploadStreamEndsWithCloseFrameWhenHandlerReturns(t *testing.T) {
	ctx := liveStreamCtx(t)
	_, url := liveStreamServer(t, func(ctx context.Context, st *UploadStream) {
		if _, err := st.Read(ctx); err != nil {
			t.Error(err)
		}
	})
	_, ticket := liveStreamClient(t, ctx, url)
	conn := liveStreamData(t, ctx, url, ticket)
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatal(err)
	}
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue
		}
		if code := websocket.CloseStatus(err); code != websocket.StatusCode(rex.CloseProviderFailed) {
			t.Fatalf("stream ended %v (code %v); want close %d", err, code, rex.CloseProviderFailed)
		}
		return
	}
}

// A download that cannot resume is tracked too: detaching the session or
// closing the control connection ends it.
func TestDownloadStreamEndsOnDetachOrControlClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, c *client.Conn)
	}{
		{"detach", func(t *testing.T, c *client.Conn) {
			if err := c.Call(liveStreamCtx(t), "session.detach", map[string]any{"session_id": liveStreamSID}, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"control close", func(t *testing.T, c *client.Conn) {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := liveStreamCtx(t)
			started := make(chan struct{})
			ended := make(chan error, 1)
			s := New()
			s.Handle("session.attach", func(ctx context.Context, c *Client, _ json.RawMessage) (any, error) {
				s.Attach(c, liveStreamSID)
				return nil, nil
			})
			s.Handle("reserve", func(ctx context.Context, c *Client, _ json.RawMessage) (any, error) {
				ticket, ttl, err := s.DownloadTicketSession(c, liveStreamSID, rex.DataBytesProtocol, func(ctx context.Context, st *DataStream) {
					close(started)
					<-ctx.Done()
					ended <- ctx.Err()
				})
				if err != nil {
					return nil, err
				}
				return map[string]any{"ticket": ticket, "expires_in_ms": ttl}, nil
			})
			_, url := finishLiveStreamServer(t, s)
			c, ticket := liveStreamClient(t, ctx, url)
			liveStreamData(t, ctx, url, ticket)
			<-started

			tc.end(t, c)
			select {
			case err := <-ended:
				if err == nil {
					t.Fatal("the download ended without an error")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the download kept running after the detach")
			}
		})
	}
}

// A resumable terminal stream outlives the control connection that made it:
// only streams that cannot resume end with it, so a client can reconnect and
// continue within the grace window.
func TestResumableStreamSurvivesControlClose(t *testing.T) {
	ctx := liveStreamCtx(t)
	started := make(chan struct{})
	ended := make(chan error, 1)
	s := New()
	s.Handle("session.attach", func(ctx context.Context, c *Client, _ json.RawMessage) (any, error) {
		s.Attach(c, liveStreamSID)
		return nil, nil
	})
	s.Data = func(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error) {
		return func(ctx context.Context, st *DataStream) {
			close(started)
			if err := st.Send(ctx, []byte("hi")); err != nil {
				ended <- err
				return
			}
			<-ctx.Done()
			ended <- ctx.Err()
		}, nil
	}
	_, url := finishLiveStreamServer(t, s)

	c, err := client.Dial(ctx, url, &client.Options{Kind: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Call(ctx, "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(ctx, "data.connect", map[string]any{
		"session_id": liveStreamSID, "block_id": "block:b", "data_ref_id": "terminal", "subprotocol": rex.DataProtocol,
	}, &tk); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ticket %q: %v", tk.Ticket, err)
	}
	ws, _, err := websocket.Dial(ctx, "ws"+url[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	if err := ws.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _, ok := termstream.ParseWelcome(msg)
	if !ok {
		t.Fatalf("handshake answer %x", msg)
	}
	<-started
	typ, msg, err := ws.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(msg) != "hi" {
		t.Fatalf("read %q, %v; want hi", msg, err)
	}

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		clients, streams := len(s.clients), len(s.streams)
		s.mu.Unlock()
		if clients == 0 {
			if streams != 1 {
				t.Fatalf("%d streams after the control connection closed, want the resumable one", streams)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not drop the closed control connection")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-ended:
		t.Fatalf("the resumable stream ended with the control connection: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// A new connection with the same principal can resume it.
	ws2, _, err := websocket.Dial(ctx, "ws"+url[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws2.CloseNow() })
	if err := ws2.Write(ctx, websocket.MessageBinary, termstream.Resume(tok, 2)); err != nil {
		t.Fatal(err)
	}
	_, msg, err = ws2.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatalf("resume answer %x, want WELCOME", msg)
	}
}

// principalKey compares who a caller is. Tailscale principals are compared by
// their stable IDs: display repeats for tagged devices and changes when a
// login is renamed.
func TestPrincipalKey(t *testing.T) {
	alice := func(display, node string) map[string]any {
		return map[string]any{"kind": "tailscale", "transport": "tailscale", "display": display, "user_id": "100", "node": node}
	}
	for _, tc := range []struct {
		name string
		p    map[string]any
		want string
	}{
		{"anonymous tcp", map[string]any{"kind": "anonymous", "transport": "tcp", "display": "192.168.1.5"}, "anonymous|tcp|192.168.1.5"},
		{"nil", nil, "<nil>|<nil>|<nil>"},
		{"tailscale user", alice("alice@example.com", "laptop"), "tailscale|user:100"},
		{"renamed user", alice("alice@corp.example.com", "laptop-2"), "tailscale|user:100"},
		{"numeric user id", map[string]any{"kind": "tailscale", "transport": "tailscale", "display": "alice@example.com", "user_id": float64(100)}, "tailscale|user:100"},
		{"tagged device", map[string]any{
			"kind": "tailscale", "transport": "tailscale", "display": "tagged-devices", "node": "ci-1", "tags": []string{"tag:ci"},
		}, "tailscale|node:ci-1"},
		{"other tagged device", map[string]any{
			"kind": "tailscale", "transport": "tailscale", "display": "tagged-devices", "node": "ci-2", "tags": []string{"tag:ci"},
		}, "tailscale|node:ci-2"},
		{"tailscale without ids", map[string]any{"kind": "tailscale", "transport": "tailscale", "display": "x"}, "tailscale|tailscale|x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := principalKey(tc.p); got != tc.want {
				t.Errorf("principalKey(%v) = %q; want %q", tc.p, got, tc.want)
			}
		})
	}
	if principalKey(alice("alice@example.com", "laptop")) == principalKey(map[string]any{
		"kind": "tailscale", "transport": "tailscale", "display": "bob@example.com", "user_id": "200", "node": "laptop",
	}) {
		t.Error("two Tailscale users share a principal key")
	}
}
