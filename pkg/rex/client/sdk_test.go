package client_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func TestDialEnv(t *testing.T) {
	t.Setenv("REX_SERVER", "")
	if _, err := client.DialEnv(t.Context(), nil); err == nil {
		t.Fatal("expected error when REX_SERVER is unset")
	}

	srv := server.New()
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	t.Setenv("REX_SERVER", hs.URL)
	c, err := client.DialEnv(t.Context(), &client.Options{Kind: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	who, err := c.Server.Whoami(t.Context())
	if err != nil || who.Principal.Kind == "" {
		t.Fatalf("Server.Whoami = %+v, %v", who, err)
	}
}

func TestReconnectAndCustomDialContext(t *testing.T) {
	srv := server.New()
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	var dialed bool
	c1, err := client.Dial(t.Context(), hs.URL, &client.Options{
		Kind: "cli",
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed = true
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !dialed {
		t.Fatal("custom DialContext was not called")
	}
	id1 := c1.Welcome.Client.ID
	token := c1.Welcome.Client.ReconnectToken
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}

	// Wait until the server registers the disconnect and saves the reconnect token.
	deadline := time.Now().Add(2 * time.Second)
	var c2 *client.Conn
	for {
		c2, err = client.Dial(t.Context(), hs.URL, &client.Options{
			Kind:           "cli",
			ReconnectToken: token,
			APIMinRevision: rex.APIMinRevision,
		})
		if err != nil {
			t.Fatal(err)
		}
		if c2.Welcome.Client.Resumed {
			break
		}
		c2.Close()
		if time.Now().After(deadline) {
			t.Fatal("expected ReconnectToken to resume client session")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { c2.Close() })
	if c2.Welcome.Client.ID != id1 {
		t.Fatalf("resumed client ID = %q, want %q", c2.Welcome.Client.ID, id1)
	}

	// Nil params pointer works cleanly on methods with optional params.
	clients, err := c2.Client.List(t.Context(), nil)
	if err != nil || len(clients.Clients) == 0 {
		t.Fatalf("Client.List(nil) = %+v, %v", clients, err)
	}
}

func TestEventBufferAndDisableEvents(t *testing.T) {
	srv := server.New()
	srv.Handle("emit_n", func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		srv.Attach(c, "s1")
		for i := range 6 {
			server.SendSessionEvent(srv, "s1", api.SessionViewChanged{Revision: int64(i + 1)})
		}
		return nil, nil
	})
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	// 1. Bounded EventBuffer drops oldest events and calls OnEventDrop.
	var mu sync.Mutex
	var dropped []client.Event
	c, err := client.Dial(t.Context(), hs.URL, &client.Options{
		EventBuffer: 2,
		OnEventDrop: func(ev client.Event) {
			mu.Lock()
			dropped = append(dropped, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "emit_n", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Close once the server finishes flushing all events (next RPC synchronizes seq).
	if _, err := c.Server.Whoami(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.Close()

	// Drain any remaining events after Close; total delivered + dropped should never grow unbounded.
	var received []client.Event
	for ev := range c.Events() {
		received = append(received, ev)
	}
	mu.Lock()
	droppedCount := len(dropped)
	mu.Unlock()
	if droppedCount == 0 {
		t.Fatalf("expected OnEventDrop to fire with EventBuffer=2 (received=%d)", len(received))
	}

	// 2. DisableEvents discards all events cleanly.
	c2, err := client.Dial(t.Context(), hs.URL, &client.Options{DisableEvents: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.Call(t.Context(), "emit_n", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Server.Whoami(t.Context()); err != nil {
		t.Fatal(err)
	}
	c2.Close()
	for ev := range c2.Events() {
		t.Fatalf("DisableEvents still delivered event: %+v", ev)
	}
}

func TestUploadAndDownloadBytesStream(t *testing.T) {
	srv := server.New()
	payload := bytes.Repeat([]byte("0123456789abcdef"), (termstream.MaxFrame/16)+5) // > 64 KiB, multi-frame
	gotUpload := make(chan []byte, 1)

	srv.Handle("begin_upload", func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		tk, ttl, err := srv.UploadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *server.UploadStream) {
			var all []byte
			for {
				msg, err := st.Read(ctx)
				if err != nil {
					gotUpload <- all
					return
				}
				all = append(all, msg...)
			}
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})
	srv.Handle("begin_download", func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		tk, ttl, err := srv.DownloadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *server.DataStream) {
			_ = st.Send(ctx, payload)
			st.Close(rex.CloseNormal, "done")
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})

	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	c, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	// Upload
	var upTk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(t.Context(), "begin_upload", nil, &upTk); err != nil {
		t.Fatal(err)
	}
	n, err := c.Upload(t.Context(), upTk.Ticket, bytes.NewReader(payload))
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("Upload = %d, %v; want %d", n, err, len(payload))
	}
	select {
	case got := <-gotUpload:
		if !bytes.Equal(got, payload) {
			t.Fatalf("uploaded %d bytes, want %d bytes matching payload", len(got), len(payload))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for uploaded payload")
	}

	// Download
	var dlTk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(t.Context(), "begin_download", nil, &dlTk); err != nil {
		t.Fatal(err)
	}
	var dlBuf bytes.Buffer
	dn, err := c.Download(t.Context(), dlTk.Ticket, &dlBuf)
	if err != nil || dn != int64(len(payload)) || !bytes.Equal(dlBuf.Bytes(), payload) {
		t.Fatalf("Download = %d, %v (len=%d); want %d matching bytes", dn, err, dlBuf.Len(), len(payload))
	}
}

func TestResumeTerminalHandshake(t *testing.T) {
	wantToken := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	const wantConsumed uint64 = 4096

	var gotToken [16]byte
	var gotConsumed uint64
	srv := server.New()
	mux := http.NewServeMux()
	mux.Handle("/api/control", srv)
	mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{rex.DataProtocol}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		_, msg, err := ws.Read(r.Context())
		if err != nil {
			return
		}
		tok, consumed, ok := termstream.ParseResume(msg)
		if !ok {
			ws.Write(r.Context(), websocket.MessageBinary, termstream.Reject(termstream.RejectMalformed))
			return
		}
		gotToken, gotConsumed = tok, consumed
		var nonceBuf [8]byte
		binary.LittleEndian.PutUint64(nonceBuf[:], 42)
		ws.Write(r.Context(), websocket.MessageBinary, termstream.Welcome(tok, 60000, 42))
		ws.Write(r.Context(), websocket.MessageBinary, []byte("resumed-bytes"))
		ws.Close(websocket.StatusNormalClosure, "done")
	})
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	c, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	st, err := c.Terminals.Resume(t.Context(), wantToken, wantConsumed)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	parts, err := st.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if gotToken != wantToken || gotConsumed != wantConsumed {
		t.Fatalf("resume handshake got token=%x consumed=%d; want %x %d", gotToken, gotConsumed, wantToken, wantConsumed)
	}
	if len(parts) != 1 || string(parts[0].Output) != "resumed-bytes" {
		t.Fatalf("parts = %+v", parts)
	}
	if st.Consumed() != wantConsumed+uint64(len("resumed-bytes")) {
		t.Fatalf("Consumed() = %d, want %d", st.Consumed(), wantConsumed+uint64(len("resumed-bytes")))
	}

	// Against pkg/rex/server (which doesn't support stream resume), RejectError is returned.
	hs2 := httptest.NewServer(server.New())
	t.Cleanup(hs2.Close)
	c2, err := client.Dial(t.Context(), hs2.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c2.Close() })
	_, err = c2.ResumeTerminal(t.Context(), wantToken, 0)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("ResumeTerminal against pkg/rex/server err = %v; want RejectUnknownTicket", err)
	}

	// Sanity check ticket base64 error path.
	if _, err := c2.Upload(t.Context(), base64.RawURLEncoding.EncodeToString([]byte("short")), bytes.NewReader(nil)); err == nil {
		t.Fatal("expected error for invalid ticket length")
	}
}
