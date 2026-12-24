package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// uploadServer has a method that mints an upload ticket and hands the bytes
// it receives to a channel.
func uploadServer(t *testing.T) (string, <-chan []byte) {
	t.Helper()
	s, url := newServer(t)
	got := make(chan []byte, 4)
	s.Handle("reserve", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		ticket, ttl, err := s.UploadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.UploadStream) {
			var all []byte
			for {
				msg, err := st.Read(ctx)
				if err != nil {
					got <- all
					return
				}
				all = append(all, msg...)
			}
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": ticket, "expires_in_ms": ttl}, nil
	})
	return url, got
}

// The bytes stream: a HELLO with the ticket, a WELCOME, then the client's
// messages, which the serving function reads in order.
func TestUploadStream(t *testing.T) {
	url, got := uploadServer(t)
	c := dial(t, url, "")
	var tk struct {
		Ticket      string `json:"ticket"`
		ExpiresInMS int    `json:"expires_in_ms"`
	}
	if err := c.Call(ctx(t), "reserve", nil, &tk); err != nil {
		t.Fatal(err)
	}
	if tk.ExpiresInMS <= 0 {
		t.Fatalf("expires_in_ms = %d", tk.ExpiresInMS)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ticket %q: %v", tk.Ticket, err)
	}
	conn := dialData(t, url, rex.DataBytesProtocol, raw)
	mustWrite(t, conn, []byte("abc"))
	mustWrite(t, conn, []byte("de"))
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		if string(b) != "abcde" {
			t.Fatalf("server read %q", b)
		}
	case <-ctx(t).Done():
		t.Fatal("the serving function never got the stream")
	}
}

// A ticket names its subprotocol: a terminal connection cannot redeem one.
func TestUploadTicketSubprotocol(t *testing.T) {
	url, _ := uploadServer(t)
	c := dial(t, url, "")
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(ctx(t), "reserve", nil, &tk); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(tk.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	conn := dialRaw(t, url, rex.DataProtocol)
	mustWrite(t, conn, termstream.Hello([16]byte(raw)))
	typ, msg, err := conn.Read(ctx(t))
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("read %v %v", typ, err)
	}
	if r, ok := termstream.ParseReject(msg); !ok || r != termstream.RejectSubprotocol {
		t.Fatalf("answer %x", msg)
	}
}

func dialData(t *testing.T, url, sub string, ticket []byte) *websocket.Conn {
	t.Helper()
	conn := dialRaw(t, url, sub)
	mustWrite(t, conn, termstream.Hello([16]byte(ticket)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, msg, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("handshake: %v %v", typ, err)
	}
	if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatalf("handshake answer %x", msg)
	}
	return conn
}

func dialRaw(t *testing.T, url, sub string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+url[len("http"):]+"/api/data", &websocket.DialOptions{Subprotocols: []string{sub}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func mustWrite(t *testing.T, conn *websocket.Conn, b []byte) {
	t.Helper()
	if err := conn.Write(context.Background(), websocket.MessageBinary, b); err != nil {
		t.Fatal(err)
	}
}

// A data ref that data.connect opens with rex.data.bytes.v1, such as a
// viewer's drop: ref, is served by Uploads: the block ends its output at
// once with an empty message, and the client's empty message ends its input,
// as Rex 1.1.0-preview.2's viewer streams did.
func TestDataConnectBytesRef(t *testing.T) {
	s, url := newServer(t)
	got := make(chan string, 1)
	s.Uploads = func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.UploadStream), error) {
		if r.DataRefID != "drop:A" {
			return nil, nil
		}
		return func(ctx context.Context, st *rexsvr.UploadStream) {
			if err := st.EndOutput(ctx); err != nil {
				t.Error(err)
			}
			var all []byte
			for {
				msg, err := st.Read(ctx)
				if err != nil {
					got <- "aborted after " + string(all)
					return
				}
				if len(msg) == 0 {
					break
				}
				all = append(all, msg...)
			}
			got <- string(all)
			st.Close(rex.CloseNormal, "")
		}, nil
	}
	c := dial(t, url, "")
	if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	connect := func(ref, sub string) ([]byte, error) {
		var tk struct{ Ticket string }
		err := c.Call(ctx(t), "data.connect", map[string]any{"session_id": sid, "block_id": "block:b", "data_ref_id": ref, "subprotocol": sub}, &tk)
		raw, _ := base64.RawURLEncoding.DecodeString(tk.Ticket)
		return raw, err
	}
	raw, err := connect("drop:A", rex.DataBytesProtocol)
	if err != nil {
		t.Fatal(err)
	}
	conn := dialData(t, url, rex.DataBytesProtocol, raw)
	if typ, msg, err := conn.Read(ctx(t)); err != nil || typ != websocket.MessageBinary || len(msg) != 0 {
		t.Fatalf("first message %v %x %v, want an empty one ending the output", typ, msg, err)
	}
	mustWrite(t, conn, []byte("ab"))
	mustWrite(t, conn, []byte("c"))
	mustWrite(t, conn, nil)
	_, _, err = conn.Read(ctx(t))
	if code := websocket.CloseStatus(err); code != rex.CloseNormal {
		t.Errorf("stream ended %v, want close %d", err, rex.CloseNormal)
	}
	if b := <-got; b != "abc" {
		t.Errorf("block read %q, want abc", b)
	}

	// Refs Uploads does not serve keep data.connect's answer.
	if _, err := connect("terminal", rex.DataBytesProtocol); !rex.IsErrorCode(err, rex.CodeBadRequest) {
		t.Errorf("bytes on a terminal ref: %v, want bad_request", err)
	}
}
