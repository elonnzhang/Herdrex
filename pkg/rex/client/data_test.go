package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// failWriteConn fails writes after fail is set while reads stay open, like a
// half-open connection.
type failWriteConn struct {
	net.Conn
	fail *atomic.Bool
}

func (c *failWriteConn) Write(p []byte) (int, error) {
	if c.fail.Load() {
		return 0, errors.New("write on half-open connection")
	}
	return c.Conn.Write(p)
}

// SendData returns promptly with an error when a write fails, instead of
// waiting for a stream end that may never come.
func TestSendDataWriteErrorClosesConnection(t *testing.T) {
	srv := server.New()
	started := make(chan struct{})
	srv.Handle("begin_send", func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		tk, ttl, err := srv.UploadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *server.UploadStream) {
			close(started)
			<-ctx.Done()
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	var fail atomic.Bool
	dialer := &net.Dialer{}
	c, err := client.Dial(t.Context(), hs.URL, &client.Options{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &failWriteConn{Conn: conn, fail: &fail}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := c.Call(t.Context(), "begin_send", nil, &tk); err != nil {
		t.Fatal(err)
	}

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.SendData(ctx, tk.Ticket, pr) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server handler never started")
	}
	fail.Store(true)
	if _, err := pw.Write([]byte("hello")); err != nil {
		t.Fatalf("writing to pipe: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("SendData returned nil after a write error")
		}
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("SendData blocked waiting for the stream to end after a write error")
	}
}
