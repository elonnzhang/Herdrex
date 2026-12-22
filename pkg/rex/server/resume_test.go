package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// newResumeServer builds a server with session.attach and a custom DataSource.
func newResumeServer(t *testing.T, dataFn func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error)) (*rexsvr.Server, string) {
	t.Helper()
	s := rexsvr.New()
	s.Handle("session.attach", func(ctx context.Context, c *rexsvr.Client, p json.RawMessage) (any, error) {
		s.Attach(c, sid)
		return map[string]any{"client_id": c.ID}, nil
	})
	s.Data = dataFn
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	t.Cleanup(s.Close)
	return s, hs.URL
}

// dialTerminalRaw connects to /api/data with HELLO and returns the raw
// WebSocket connection plus the WELCOME token, keepMillis, and nonce.
func dialTerminalRaw(t *testing.T, url string, c *client.Conn) (*websocket.Conn, [16]byte, uint32, uint64) {
	t.Helper()
	tk := ticket(t, c)
	ws := dialRaw(t, url, rex.DataProtocol)
	ws.SetReadLimit(rex.MaxMessageBytes)
	mustWrite(t, ws, termstream.Hello(tk))
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	tok, keep, nonce, ok := termstream.ParseWelcome(msg)
	if !ok {
		t.Fatalf("HELLO reply = %x, want WELCOME", msg)
	}
	return ws, tok, keep, nonce
}

// readExactBytes reads raw binary WebSocket frames until at least n bytes have
// been collected, returning the collected bytes.
func readExactBytes(t *testing.T, ws *websocket.Conn, n int) []byte {
	t.Helper()
	var buf []byte
	for len(buf) < n {
		typ, msg, err := ws.Read(ctx(t))
		if err != nil {
			t.Fatalf("readExactBytes got %d/%d bytes before err: %v", len(buf), n, err)
		}
		if typ != websocket.MessageBinary {
			t.Fatalf("unexpected frame type %v", typ)
		}
		buf = append(buf, msg...)
	}
	return buf
}

// waitChan waits for ch to be signaled before the test context expires.
func waitChan(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx(t).Done():
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestResumeMidStreamExactReplay(t *testing.T) {
	sendChunk2 := make(chan struct{})
	chunk2Sent := make(chan struct{})
	sendChunk3 := make(chan struct{})
	serveDone := make(chan struct{})

	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, termstream.BlankSnapshot); err != nil {
				t.Errorf("send snapshot: %v", err)
				return
			}
			if err := st.Send(ctx, termstream.Resize(st.Nonce, 80, 24, 8, 16, st.Client.ID)); err != nil {
				t.Errorf("send resize: %v", err)
				return
			}
			if err := st.Send(ctx, []byte("chunk-1-")); err != nil {
				t.Errorf("send chunk 1: %v", err)
				return
			}
			select {
			case <-sendChunk2:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, []byte("chunk-2-during-disconnect-")); err != nil {
				t.Errorf("send chunk 2 while detached: %v", err)
				return
			}
			close(chunk2Sent)
			select {
			case <-sendChunk3:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, []byte("chunk-3-live")); err != nil {
				t.Errorf("send chunk 3: %v", err)
				return
			}
			if err := st.Send(ctx, termstream.ChildExited(st.Nonce, 0)); err != nil {
				t.Errorf("send child_exited: %v", err)
				return
			}
			st.Close(rex.CloseBlockClosed, "block closed")
		}, nil
	})

	c := dial(t, url, "resume-test")
	ws1, tok1, keep1, nonce1 := dialTerminalRaw(t, url, c)
	if nonce1 == 0 || keep1 != 60000 {
		t.Fatalf("initial welcome nonce=%d keep=%d", nonce1, keep1)
	}

	wantPrefix := append([]byte{}, termstream.BlankSnapshot...)
	wantPrefix = append(wantPrefix, termstream.Resize(nonce1, 80, 24, 8, 16, c.Welcome.Client.ID)...)
	wantPrefix = append(wantPrefix, []byte("chunk-1-")...)

	got1 := readExactBytes(t, ws1, len(wantPrefix))
	if !bytes.Equal(got1, wantPrefix) {
		t.Fatalf("first phase bytes mismatch: got %d bytes, want %d", len(got1), len(wantPrefix))
	}
	consumed1 := uint64(len(got1))

	// Drop connection abnormally (not 1000) so server keeps the stream in grace window.
	ws1.CloseNow()

	// Produce chunk 2 while disconnected.
	close(sendChunk2)
	waitChan(t, chunk2Sent, "chunk 2 sent during disconnect")

	// Resume using the high-level client SDK.
	st2, err := c.Terminals.Resume(ctx(t), tok1, consumed1)
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	defer st2.Close()

	if st2.Nonce != nonce1 {
		t.Fatalf("resumed nonce = %d, want %d", st2.Nonce, nonce1)
	}
	if st2.Token == tok1 {
		t.Fatal("expected server to rotate reconnect token on RESUME")
	}
	if st2.KeepMillis != 60000 {
		t.Fatalf("resumed keep = %d, want 60000", st2.KeepMillis)
	}

	// Old token must now be invalid.
	_, err = c.Terminals.Resume(ctx(t), tok1, consumed1)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("reusing old token: err = %v, want RejectUnknownTicket", err)
	}

	// Signal live chunk 3 and collect all remaining output + APC messages until close.
	close(sendChunk3)
	var out []byte
	var gotChildExited bool
	for {
		parts, err := st2.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok {
			if ce.Code != rex.CloseBlockClosed {
				t.Fatalf("close code = %d (%q), want %d", ce.Code, ce.Reason, rex.CloseBlockClosed)
			}
			break
		}
		if err != nil {
			t.Fatalf("st2.Read: %v", err)
		}
		for _, p := range parts {
			if p.Type == "child_exited" {
				gotChildExited = true
			} else if p.Type == "" {
				out = append(out, p.Output...)
			}
		}
	}
	wantRest := "chunk-2-during-disconnect-chunk-3-live"
	if string(out) != wantRest {
		t.Fatalf("resumed output = %q, want %q", out, wantRest)
	}
	if !gotChildExited {
		t.Fatal("missing child_exited APC message after resume")
	}
	wantTotal := consumed1 + uint64(len(wantRest)) + uint64(len(termstream.ChildExited(nonce1, 0)))
	if st2.Consumed() != wantTotal {
		t.Fatalf("st2.Consumed() = %d, want %d", st2.Consumed(), wantTotal)
	}
	waitChan(t, serveDone, "DataSource goroutine exit")
}

func TestResumePartialOffsetAndMultipleReconnects(t *testing.T) {
	sendPart2 := make(chan struct{})
	sendPart3 := make(chan struct{})
	serveDone := make(chan struct{})

	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, []byte("0123456789")); err != nil {
				return
			}
			select {
			case <-sendPart2:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, []byte("ABCDEFGHIJ")); err != nil {
				return
			}
			select {
			case <-sendPart3:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, []byte("klmnop")); err != nil {
				return
			}
			st.Close(rex.CloseNormal, "done")
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, nonce1 := dialTerminalRaw(t, url, c)
	got1 := readExactBytes(t, ws1, 10)
	if string(got1) != "0123456789" {
		t.Fatalf("got1 = %q", got1)
	}
	ws1.CloseNow()

	// Pretend client only consumed 4 bytes before dropping (6 bytes lost in flight).
	ws2 := dialRaw(t, url, rex.DataProtocol)
	mustWrite(t, ws2, termstream.Resume(tok1, 4))
	_, msg, err := ws2.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	tok2, _, nonce2, ok := termstream.ParseWelcome(msg)
	if !ok || nonce2 != nonce1 || tok2 == tok1 {
		t.Fatalf("resume #1 welcome ok=%v nonce=%d tokChanged=%v", ok, nonce2, tok2 != tok1)
	}
	close(sendPart2)
	// Must replay bytes [4, 10) = "456789" followed by "ABCDEFGHIJ".
	got2 := readExactBytes(t, ws2, 16)
	if string(got2) != "456789ABCDEFGHIJ" {
		t.Fatalf("got2 = %q, want 456789ABCDEFGHIJ", got2)
	}
	ws2.CloseNow()

	// Second resume from offset 20 (caught up), then receive live part 3.
	st3, err := c.Terminals.Resume(ctx(t), tok2, 20)
	if err != nil {
		t.Fatalf("resume #2: %v", err)
	}
	defer st3.Close()
	close(sendPart3)
	var out []byte
	for {
		parts, err := st3.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok {
			if ce.Code != rex.CloseNormal {
				t.Fatalf("close code = %d, want %d", ce.Code, rex.CloseNormal)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			out = append(out, p.Output...)
		}
	}
	if string(out) != "klmnop" {
		t.Fatalf("got3 = %q, want klmnop", out)
	}
	waitChan(t, serveDone, "DataSource exit")
}

func TestResumeReplacesStaleOpenConnection(t *testing.T) {
	sendLive := make(chan struct{})
	serveDone := make(chan struct{})

	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, []byte("first")); err != nil {
				return
			}
			select {
			case <-sendLive:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, []byte("second")); err != nil {
				return
			}
			st.Close(rex.CloseNormal, "done")
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
	got1 := readExactBytes(t, ws1, 5)
	if string(got1) != "first" {
		t.Fatalf("got1 = %q", got1)
	}

	// Keep ws1 open (simulating half-open TCP) and resume on a new connection.
	st2, err := c.Terminals.Resume(ctx(t), tok1, 5)
	if err != nil {
		t.Fatalf("Resume while old conn open: %v", err)
	}
	defer st2.Close()

	// Stale connection ws1 must be closed by server.
	if _, _, err := ws1.Read(ctx(t)); err == nil {
		t.Fatal("expected stale ws1 to be closed after RESUME")
	}

	close(sendLive)
	var out []byte
	for {
		parts, err := st2.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok && ce.Code == rex.CloseNormal {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			out = append(out, p.Output...)
		}
	}
	if string(out) != "second" {
		t.Fatalf("st2 output = %q, want second", out)
	}
	waitChan(t, serveDone, "DataSource exit")
}

func TestResumeRejectNormalCloseAndBackendClose(t *testing.T) {
	t.Run("client_normal_close_1000_ends_stream", func(t *testing.T) {
		serveDone := make(chan struct{})
		_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
			return func(ctx context.Context, st *rexsvr.DataStream) {
				defer close(serveDone)
				_ = st.Send(ctx, []byte("hello"))
				<-ctx.Done()
			}, nil
		})
		c := dial(t, url, "")
		if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
			t.Fatal(err)
		}
		st, err := c.Terminal(ctx(t), sid, "block:b")
		if err != nil {
			t.Fatal(err)
		}
		parts, err := st.Read(ctx(t))
		if err != nil || len(parts) != 1 || string(parts[0].Output) != "hello" {
			t.Fatalf("Read = %+v, %v", parts, err)
		}
		// Normal close (1000) must immediately cancel DataSource and disallow RESUME.
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		waitChan(t, serveDone, "DataSource canceled on client 1000 close")

		_, err = c.Terminals.Resume(ctx(t), st.Token, st.Consumed())
		var rej *client.RejectError
		if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
			t.Fatalf("RESUME after 1000 close: err = %v, want RejectUnknownTicket", err)
		}
	})

	t.Run("backend_close_disallows_resume", func(t *testing.T) {
		triggerClose := make(chan struct{})
		serveDone := make(chan struct{})
		_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
			return func(ctx context.Context, st *rexsvr.DataStream) {
				defer close(serveDone)
				_ = st.Send(ctx, []byte("hello"))
				select {
				case <-triggerClose:
				case <-ctx.Done():
					return
				}
				st.Close(rex.CloseBlockClosed, "block closed")
			}, nil
		})
		c := dial(t, url, "")
		ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
		_ = readExactBytes(t, ws1, 5)
		ws1.CloseNow()

		close(triggerClose)
		waitChan(t, serveDone, "DataSource closed while detached")

		_, err := c.Terminals.Resume(ctx(t), tok1, 5)
		var rej *client.RejectError
		if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
			t.Fatalf("RESUME after backend close: err = %v, want RejectUnknownTicket", err)
		}
	})
}

func TestResumeRejectOffsetAheadOfStream(t *testing.T) {
	serveDone := make(chan struct{})
	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			_ = st.Send(ctx, []byte("0123456789"))
			<-ctx.Done()
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
	_ = readExactBytes(t, ws1, 10)
	ws1.CloseNow()

	// Consumed offset 11 > total 10 -> RejectMalformed (0x05) and end the stream.
	_, err := c.Terminals.Resume(ctx(t), tok1, 11)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectMalformed {
		t.Fatalf("RESUME with offset > total: err = %v, want RejectMalformed (0x05)", err)
	}
	waitChan(t, serveDone, "DataSource canceled on invalid offset")

	// Stream was ended, so even valid offset 10 now gets RejectUnknownTicket.
	_, err = c.Terminals.Resume(ctx(t), tok1, 10)
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("subsequent RESUME after bad offset: err = %v, want RejectUnknownTicket", err)
	}
}

func TestResumeRejectOffsetEvictedOverflow(t *testing.T) {
	overflowStart := make(chan struct{})
	overflowDone := make(chan struct{})
	serveDone := make(chan struct{})

	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, []byte("init")); err != nil {
				return
			}
			select {
			case <-overflowStart:
			case <-ctx.Done():
				return
			}
			// Write > 2 MiB while detached so offset 4 is evicted from the ring buffer.
			chunk := bytes.Repeat([]byte("X"), 64<<10)
			for i := 0; i < 40; i++ { // 2.5 MiB
				if err := st.Send(ctx, chunk); err != nil {
					t.Errorf("Send during grace window failed at %d: %v", i, err)
					return
				}
			}
			close(overflowDone)
			<-ctx.Done()
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
	got := readExactBytes(t, ws1, 4)
	if string(got) != "init" {
		t.Fatalf("got = %q", got)
	}
	ws1.CloseNow()

	close(overflowStart)
	waitChan(t, overflowDone, "overflow writes during grace window")

	// Offset 4 was evicted -> RejectUnavailable (0x03) and stream terminated.
	_, err := c.Terminals.Resume(ctx(t), tok1, 4)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnavailable {
		t.Fatalf("RESUME with evicted offset: err = %v, want RejectUnavailable (0x03)", err)
	}
	waitChan(t, serveDone, "DataSource canceled after evicted RESUME")
}

func TestResumeRejectWrongPrincipalPreservesStream(t *testing.T) {
	sendAfterResume := make(chan struct{})
	serveDone := make(chan struct{})

	s, tcpURL := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, []byte("secret-1-")); err != nil {
				return
			}
			select {
			case <-sendAfterResume:
			case <-ctx.Done():
				return
			}
			_ = st.Send(ctx, []byte("secret-2"))
			st.Close(rex.CloseNormal, "done")
		}, nil
	})

	dir, err := os.MkdirTemp("/tmp", "hxr")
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

	unixHTTP := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}}
	ws1, _, err := websocket.Dial(ctx(t), "ws://rex/api/data", &websocket.DialOptions{
		HTTPClient:   unixHTTP,
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, ws1, termstream.Hello(tk))
	_, msg, err := ws1.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	tok1, _, _, ok := termstream.ParseWelcome(msg)
	if !ok {
		t.Fatalf("unix HELLO reply = %x", msg)
	}
	got1 := readExactBytes(t, ws1, len("secret-1-"))
	if string(got1) != "secret-1-" {
		t.Fatalf("got1 = %q", got1)
	}
	ws1.CloseNow()

	// Wrong principal (TCP) tries to resume the Unix client's stream -> RejectUnknownTicket.
	tcpClient := dial(t, tcpURL, "tcp")
	_, err = tcpClient.Terminals.Resume(ctx(t), tok1, uint64(len(got1)))
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("wrong-principal RESUME: err = %v, want RejectUnknownTicket", err)
	}

	// Original Unix principal must still be able to resume!
	st2, err := unixClient.Terminals.Resume(ctx(t), tok1, uint64(len(got1)))
	if err != nil {
		t.Fatalf("legitimate unix RESUME after wrong-principal attempt failed: %v", err)
	}
	defer st2.Close()
	close(sendAfterResume)
	var out []byte
	for {
		parts, err := st2.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok && ce.Code == rex.CloseNormal {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			out = append(out, p.Output...)
		}
	}
	if string(out) != "secret-2" {
		t.Fatalf("unix resumed output = %q, want secret-2", out)
	}
	waitChan(t, serveDone, "DataSource exit")
}

func TestResumeRejectSubprotocolMismatch(t *testing.T) {
	sendAfter := make(chan struct{})
	serveDone := make(chan struct{})
	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			_ = st.Send(ctx, []byte("hello"))
			select {
			case <-sendAfter:
			case <-ctx.Done():
				return
			}
			_ = st.Send(ctx, []byte("world"))
			st.Close(rex.CloseNormal, "done")
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
	_ = readExactBytes(t, ws1, 5)
	ws1.CloseNow()

	// RESUME on rex.data.bytes.v1 must fail with RejectSubprotocol (0x07).
	wsWrong := dialRaw(t, url, rex.DataBytesProtocol)
	mustWrite(t, wsWrong, termstream.Resume(tok1, 5))
	_, reply, err := wsWrong.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if reason, ok := termstream.ParseReject(reply); !ok || reason != termstream.RejectSubprotocol {
		t.Fatalf("RESUME on bytes subprotocol: got %x (reason=%v ok=%v), want RejectSubprotocol", reply, reason, ok)
	}

	// Terminal stream must still be resumable on rex.data.terminal.v1.
	st2, err := c.Terminals.Resume(ctx(t), tok1, 5)
	if err != nil {
		t.Fatalf("RESUME on terminal subprotocol after wrong subprotocol attempt: %v", err)
	}
	defer st2.Close()
	close(sendAfter)
	var out []byte
	for {
		parts, err := st2.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok && ce.Code == rex.CloseNormal {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			out = append(out, p.Output...)
		}
	}
	if string(out) != "world" {
		t.Fatalf("output = %q, want world", out)
	}
	waitChan(t, serveDone, "DataSource exit")
}

func TestResumeCancelledOnSessionDetach(t *testing.T) {
	t.Run("while_detached_in_grace_window", func(t *testing.T) {
		sendInGrace := make(chan struct{})
		sentInGrace := make(chan struct{})
		serveDone := make(chan struct{})
		_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
			return func(ctx context.Context, st *rexsvr.DataStream) {
				defer close(serveDone)
				if err := st.Send(ctx, []byte("hello")); err != nil {
					return
				}
				select {
				case <-sendInGrace:
				case <-ctx.Done():
					return
				}
				// Verify stream is genuinely still alive during grace window before detach.
				if err := st.Send(ctx, []byte("-buffered")); err != nil {
					t.Errorf("Send during grace window before detach failed: %v", err)
					return
				}
				close(sentInGrace)
				<-ctx.Done()
			}, nil
		})

		c := dial(t, url, "")
		ws1, tok1, _, _ := dialTerminalRaw(t, url, c)
		_ = readExactBytes(t, ws1, 5)
		ws1.CloseNow()

		close(sendInGrace)
		waitChan(t, sentInGrace, "buffered send during grace window")

		if err := c.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
			t.Fatal(err)
		}
		waitChan(t, serveDone, "DataSource canceled on session.detach")

		_, err := c.Terminals.Resume(ctx(t), tok1, 5)
		var rej *client.RejectError
		if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
			t.Fatalf("RESUME after session.detach: err = %v, want RejectUnknownTicket", err)
		}
	})

	t.Run("while_actively_connected", func(t *testing.T) {
		serveDone := make(chan struct{})
		_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
			return func(ctx context.Context, st *rexsvr.DataStream) {
				defer close(serveDone)
				_ = st.Send(ctx, []byte("live"))
				<-ctx.Done()
			}, nil
		})

		c := dial(t, url, "")
		if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
			t.Fatal(err)
		}
		st, err := c.Terminal(ctx(t), sid, "block:b")
		if err != nil {
			t.Fatal(err)
		}
		if parts, err := st.Read(ctx(t)); err != nil || len(parts) != 1 || string(parts[0].Output) != "live" {
			t.Fatalf("Read = %+v, %v", parts, err)
		}
		if err := c.Call(ctx(t), "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
			t.Fatal(err)
		}
		_, err = st.Read(ctx(t))
		var ce *client.CloseError
		if !errors.As(err, &ce) || ce.Code != rex.CloseProviderCanceled {
			t.Fatalf("Read after session.detach: err = %v, want CloseProviderCanceled (%d)", err, rex.CloseProviderCanceled)
		}
		waitChan(t, serveDone, "DataSource canceled on active session.detach")

		_, err = c.Terminals.Resume(ctx(t), st.Token, st.Consumed())
		var rej *client.RejectError
		if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
			t.Fatalf("RESUME after active session.detach: err = %v, want RejectUnknownTicket", err)
		}
	})
}

func TestResumeFromZeroOffset(t *testing.T) {
	sendAll := make(chan struct{})
	sentAll := make(chan struct{})
	serveDone := make(chan struct{})
	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			select {
			case <-sendAll:
			case <-ctx.Done():
				return
			}
			_ = st.Send(ctx, []byte("from-zero"))
			close(sentAll)
			<-ctx.Done()
		}, nil
	})

	c := dial(t, url, "")
	ws1, tok1, _, nonce1 := dialTerminalRaw(t, url, c)
	// Drop immediately after WELCOME before consuming any payload bytes.
	ws1.CloseNow()

	close(sendAll)
	waitChan(t, sentAll, "backend sent bytes while detached at offset 0")

	st2, err := c.Terminals.Resume(ctx(t), tok1, 0)
	if err != nil {
		t.Fatalf("Resume at offset 0: %v", err)
	}
	if st2.Nonce != nonce1 {
		t.Fatalf("nonce = %d, want %d", st2.Nonce, nonce1)
	}
	parts, err := st2.Read(ctx(t))
	if err != nil || len(parts) != 1 || string(parts[0].Output) != "from-zero" {
		t.Fatalf("Read after offset-0 resume = %+v, %v", parts, err)
	}
	if st2.Consumed() != uint64(len("from-zero")) {
		t.Fatalf("Consumed = %d, want %d", st2.Consumed(), len("from-zero"))
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	waitChan(t, serveDone, "DataSource exit after 1000 close")
}

func TestResumeImmediateZeroOffsetRightAfterWelcome(t *testing.T) {
	const attempts = 20
	for i := 0; i < attempts; i++ {
		sendData := make(chan struct{})
		serveDone := make(chan struct{})
		_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
			return func(ctx context.Context, st *rexsvr.DataStream) {
				defer close(serveDone)
				select {
				case <-sendData:
				case <-ctx.Done():
					return
				}
				_ = st.Send(ctx, []byte("immediate-zero"))
				st.Close(rex.CloseNormal, "done")
			}, nil
		})

		c := dial(t, url, "")
		ws1, tok1, _, nonce1 := dialTerminalRaw(t, url, c)
		// Immediately RESUME(tok1, 0) without waiting for backend output or ws1 teardown.
		ws1.CloseNow()
		st2, err := c.Terminals.Resume(ctx(t), tok1, 0)
		if err != nil {
			t.Fatalf("attempt %d: immediate RESUME(tok, 0) right after WELCOME failed: %v", i, err)
		}
		if st2.Nonce != nonce1 {
			t.Fatalf("attempt %d: nonce = %d, want %d", i, st2.Nonce, nonce1)
		}
		close(sendData)
		var out []byte
		for {
			parts, err := st2.Read(ctx(t))
			if ce, ok := errors.AsType[*client.CloseError](err); ok && ce.Code == rex.CloseNormal {
				break
			}
			if err != nil {
				t.Fatalf("attempt %d: st2.Read: %v", i, err)
			}
			for _, p := range parts {
				out = append(out, p.Output...)
			}
		}
		if string(out) != "immediate-zero" {
			t.Fatalf("attempt %d: out = %q, want immediate-zero", i, out)
		}
		waitChan(t, serveDone, "DataSource exit")
	}
}

func TestResumeBackendCloseCancelsDataSourceContext(t *testing.T) {
	serveDone := make(chan struct{})
	_, url := newResumeServer(t, func(ctx context.Context, c *rexsvr.Client, r rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, st *rexsvr.DataStream) {
			defer close(serveDone)
			if err := st.Send(ctx, []byte("final-payload")); err != nil {
				t.Errorf("send final-payload: %v", err)
				return
			}
			st.Close(rex.CloseBlockClosed, "block closed")
			// Wait on ctx.Done() after st.Close; must unblock promptly without leaking.
			<-ctx.Done()
		}, nil
	})

	c := dial(t, url, "")
	if err := c.Call(ctx(t), "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}
	st, err := c.Terminal(ctx(t), sid, "block:b")
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for {
		parts, err := st.Read(ctx(t))
		if ce, ok := errors.AsType[*client.CloseError](err); ok {
			if ce.Code != rex.CloseBlockClosed {
				t.Fatalf("close code = %d (%q), want %d", ce.Code, ce.Reason, rex.CloseBlockClosed)
			}
			break
		}
		if err != nil {
			t.Fatalf("st.Read: %v", err)
		}
		for _, p := range parts {
			out = append(out, p.Output...)
		}
	}
	if string(out) != "final-payload" {
		t.Fatalf("output = %q, want final-payload", out)
	}
	waitChan(t, serveDone, "DataSource context canceled after st.Close")
}

func TestDataBytesDownloadNotResumable(t *testing.T) {
	s, url := newResumeServer(t, nil)
	payload := bytes.Repeat([]byte("download-bytes-"), 100)
	var dlDone sync.WaitGroup
	dlDone.Add(1)
	s.Handle("dl", func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		tk, ttl, err := s.DownloadTicket(c, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.DataStream) {
			defer dlDone.Done()
			_ = st.Send(ctx, payload)
			st.Close(rex.CloseNormal, "done")
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": tk, "expires_in_ms": ttl}, nil
	})

	c := dial(t, url, "")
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
	ws := dialRaw(t, url, rex.DataBytesProtocol)
	mustWrite(t, ws, termstream.Hello([16]byte(raw)))
	_, msg, err := ws.Read(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _, ok := termstream.ParseWelcome(msg)
	if !ok {
		t.Fatalf("download welcome = %x", msg)
	}
	got := readExactBytes(t, ws, len(payload))
	if !bytes.Equal(got, payload) {
		t.Fatal("download payload mismatch")
	}
	// Read the server's close frame so the download handshake completes immediately.
	if _, _, err := ws.Read(ctx(t)); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("download close status = %v (err=%v), want 1000", websocket.CloseStatus(err), err)
	}
	dlDone.Wait()

	// Download token must not be resumable on terminal or bytes subprotocols.
	_, err = c.Terminals.Resume(ctx(t), tok, 0)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("RESUME download token on terminal: err = %v, want RejectUnknownTicket", err)
	}
}
