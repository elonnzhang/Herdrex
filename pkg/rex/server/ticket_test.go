package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// ticket attaches c and asks for a terminal data ticket.
func ticket(t *testing.T, c *client.Conn) [16]byte {
	t.Helper()
	if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	var tk struct {
		Ticket string `json:"ticket"`
	}
	err := c.Call(ctx(t), "data.connect", map[string]any{
		"session_id": sid, "block_id": "block:b", "data_ref_id": "terminal", "subprotocol": rex.DataProtocol,
	}, &tk)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ticket %q: %v", tk.Ticket, err)
	}
	return [16]byte(raw)
}

// waitGone waits until the server no longer lists the client.
func waitGone(t *testing.T, s *rexsvr.Server, id string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !slices.ContainsFunc(s.Clients(), func(c *rexsvr.Client) bool { return c.ID == id }) {
			return
		}
	}
	t.Fatalf("client %s still connected", id)
}

// redeem sends a data HELLO with the ticket and returns the server's answer.
func redeem(t *testing.T, url string, tk [16]byte) []byte {
	t.Helper()
	ws, _, err := websocket.Dial(ctx(t), url+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx(t), websocket.MessageBinary, termstream.Hello(tk)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

// A data ticket needs its control connection to stay attached to the
// session. Detaching or disconnecting revokes it.
func TestTicketRevoked(t *testing.T) {
	s, url := newServer(t)
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, c *client.Conn)
	}{
		{"detach", func(t *testing.T, c *client.Conn) {
			if err := c.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"disconnect", func(t *testing.T, c *client.Conn) {
			c.Close()
			waitGone(t, s, c.Welcome.Client.ID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t, url, "")
			tk := ticket(t, c)
			tc.end(t, c)
			if r, ok := termstream.ParseReject(redeem(t, url, tk)); !ok || r != termstream.RejectUnknownTicket {
				t.Fatalf("redeemed a ticket after %s", tc.name)
			}
		})
	}
	c := dial(t, url, "")
	if _, _, _, ok := termstream.ParseWelcome(redeem(t, url, ticket(t, c))); !ok {
		t.Fatal("an attached client's ticket was refused")
	}
}

func TestTruncatedTerminalResumeIsMalformed(t *testing.T) {
	_, url := newServer(t)
	for _, length := range []int{1, 17, 24} {
		t.Run(strconv.Itoa(length), func(t *testing.T) {
			ws, _, err := websocket.Dial(ctx(t), url+"/api/data", &websocket.DialOptions{
				Subprotocols: []string{rex.DataProtocol},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			frame := make([]byte, length)
			frame[0] = 0x02
			if err := ws.Write(ctx(t), websocket.MessageBinary, frame); err != nil {
				t.Fatal(err)
			}
			kind, reply, err := ws.Read(ctx(t))
			reason, ok := termstream.ParseReject(reply)
			if err != nil || kind != websocket.MessageBinary || !ok || reason != termstream.RejectMalformed {
				t.Errorf("truncated RESUME of %d bytes: got %x (%v), want malformed rejection", length, reply, err)
			}
		})
	}
}

func TestFullTerminalResumeIsUnknownTicket(t *testing.T) {
	_, url := newServer(t)
	ws, _, err := websocket.Dial(ctx(t), url+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	var tok [16]byte
	copy(tok[:], "0123456789abcdef")
	if err := ws.Write(ctx(t), websocket.MessageBinary, termstream.Resume(tok, 42)); err != nil {
		t.Fatal(err)
	}
	kind, reply, err := ws.Read(ctx(t))
	reason, ok := termstream.ParseReject(reply)
	if err != nil || kind != websocket.MessageBinary || !ok || reason != termstream.RejectUnknownTicket {
		t.Fatalf("full 25-byte RESUME: got %x (%v), want unknown ticket (0x01)", reply, err)
	}
}

func TestSessionDataTicketsRevokedOnDetach(t *testing.T) {
	s, url := newServer(t)
	const otherSID = "session:other"
	s.Handle("attach.other", func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		s.Attach(c, otherSID)
		return nil, nil
	})
	s.Handle("dl.session", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		json.Unmarshal(p, &req)
		tk, ttl, err := s.DownloadTicketSession(c, req.SessionID, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.DataStream) {
			st.Send(ctx, []byte("ok"))
			st.Close(rex.CloseNormal, "")
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})
	s.Handle("ul.session", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		json.Unmarshal(p, &req)
		tk, ttl, err := s.UploadTicketSession(c, req.SessionID, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.UploadStream) {
			st.Close(rex.CloseNormal, "")
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})

	decodeTicket := func(c *client.Conn, method, sessionID string) [16]byte {
		t.Helper()
		var tk struct {
			Ticket string `json:"ticket"`
		}
		if err := c.Call(ctx(t), method, map[string]any{"session_id": sessionID}, &tk); err != nil {
			t.Fatal(err)
		}
		raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
		if err != nil || len(raw) != 16 {
			t.Fatalf("ticket %q: %v", tk.Ticket, err)
		}
		return [16]byte(raw)
	}
	redeemBytes := func(tk [16]byte) []byte {
		t.Helper()
		ws := dialRaw(t, url, rex.DataBytesProtocol)
		mustWrite(t, ws, termstream.Hello(tk))
		_, msg, err := ws.Read(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}

	c := dial(t, url, "")
	if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx(t), "attach.other", nil, nil); err != nil {
		t.Fatal(err)
	}
	dlSid := decodeTicket(c, "dl.session", sid)
	ulSid := decodeTicket(c, "ul.session", sid)
	dlOther := decodeTicket(c, "dl.session", otherSID)

	if err := c.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	if r, ok := termstream.ParseReject(redeemBytes(dlSid)); !ok || r != termstream.RejectUnknownTicket {
		t.Fatalf("DownloadTicketSession not revoked on detach: reason=%v ok=%v", r, ok)
	}
	if r, ok := termstream.ParseReject(redeemBytes(ulSid)); !ok || r != termstream.RejectUnknownTicket {
		t.Fatalf("UploadTicketSession not revoked on detach: reason=%v ok=%v", r, ok)
	}
	if _, _, _, ok := termstream.ParseWelcome(redeemBytes(dlOther)); !ok {
		t.Fatal("unrelated session's DownloadTicketSession was revoked")
	}
}

func TestDataSubprotocolRequired(t *testing.T) {
	_, url := newServer(t)
	for _, tc := range []struct {
		name string
		subs []string
	}{
		{"empty", nil},
		{"wrong", []string{"rex.data.unknown.v1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _, err := websocket.Dial(ctx(t), url+"/api/data", &websocket.DialOptions{
				Subprotocols: tc.subs,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			kind, reply, err := ws.Read(ctx(t))
			reason, ok := termstream.ParseReject(reply)
			if err != nil || kind != websocket.MessageBinary || !ok || reason != termstream.RejectSubprotocol {
				t.Fatalf("subprotocol %v: got %x (%v), want RejectSubprotocol", tc.subs, reply, err)
			}
		})
	}
}

func TestDataTicketPrincipalMismatch(t *testing.T) {
	s, tcpURL := newServer(t)

	dir, err := os.MkdirTemp("/tmp", "hxs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "rex.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: s}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })

	unixClient := dial(t, "unix://"+sockPath, "unix")
	tk := ticket(t, unixClient)

	// Redeeming a Unix-socket ticket over TCP fails with RejectUnknownTicket.
	if r, ok := termstream.ParseReject(redeem(t, tcpURL, tk)); !ok || r != termstream.RejectUnknownTicket {
		t.Fatalf("cross-principal redeem: reason=%v ok=%v, want RejectUnknownTicket", r, ok)
	}

	// Redeeming a Unix-socket ticket over the Unix socket succeeds.
	tk2 := ticket(t, unixClient)
	unixHTTP := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}}
	ws, _, err := websocket.Dial(ctx(t), "ws://rex/api/data", &websocket.DialOptions{
		HTTPClient:   unixHTTP,
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx(t), websocket.MessageBinary, termstream.Hello(tk2)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatalf("same-principal unix redeem failed: %x", msg)
	}
}
