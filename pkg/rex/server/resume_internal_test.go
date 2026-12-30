package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func TestByteRing(t *testing.T) {
	r := newByteRing(10)
	if r.oldest() != 0 || r.total != 0 {
		t.Fatalf("initial oldest=%d total=%d", r.oldest(), r.total)
	}

	// Linear growth below cap.
	r.write([]byte("0123456"))
	if r.oldest() != 0 || r.total != 7 {
		t.Fatalf("after 7: oldest=%d total=%d", r.oldest(), r.total)
	}
	if got := string(r.readChunk(nil, 0, 100)); got != "0123456" {
		t.Fatalf("readChunk(0) = %q", got)
	}
	if got := string(r.readChunk(nil, 3, 2)); got != "34" {
		t.Fatalf("readChunk(3,2) = %q", got)
	}

	// Transition from linear to wrapped ring.
	r.write([]byte("789AB")) // total=12, retained="23456789AB" (oldest=2)
	if r.oldest() != 2 || r.total != 12 {
		t.Fatalf("after wrap: oldest=%d total=%d", r.oldest(), r.total)
	}
	if got := string(r.readChunk(nil, 2, 100)); got != "23456789AB" {
		t.Fatalf("after wrap readChunk(2) = %q, want 23456789AB", got)
	}
	if got := string(r.readChunk(nil, 9, 100)); got != "9AB" {
		t.Fatalf("after wrap readChunk(9) = %q, want 9AB", got)
	}

	// Subsequent wrapped write crossing boundary again.
	r.write([]byte("CDEF"))  // total=16, retained="6789ABCDEF"
	r.write([]byte("GHIJK")) // total=21, retained="BCDEFGHIJK"
	if r.oldest() != 11 || r.total != 21 {
		t.Fatalf("after multi-wrap: oldest=%d total=%d", r.oldest(), r.total)
	}
	for off := uint64(11); off <= 21; off++ {
		want := "BCDEFGHIJK"[off-11:]
		got := string(r.readChunk(nil, off, 100))
		if got != want {
			t.Fatalf("readChunk(%d) = %q, want %q", off, got, want)
		}
	}

	// Single write >= cap replaces entire buffer cleanly.
	r.write([]byte("0123456789xyz")) // len 13 >= 10 -> total=34, retained="3456789xyz" (oldest=24)
	if r.oldest() != 24 || r.total != 34 {
		t.Fatalf("after big write: oldest=%d total=%d", r.oldest(), r.total)
	}
	if got := string(r.readChunk(nil, 24, 100)); got != "3456789xyz" {
		t.Fatalf("after big write readChunk(24) = %q, want 3456789xyz", got)
	}
	if got := string(r.readChunk(nil, 26, 4)); got != "5678" {
		t.Fatalf("after big write readChunk(26,4) = %q, want 5678", got)
	}
}

func TestResumeGraceTTLExpiresAndCancelsDataSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	serveDone := make(chan struct{})
	s := New()
	s.streamKeep = 60 * time.Millisecond
	s.Handle("session.attach", func(ctx context.Context, c *Client, p json.RawMessage) (any, error) {
		s.Attach(c, "session:ttl")
		return map[string]any{"client_id": c.ID}, nil
	})
	s.Data = func(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error) {
		return func(ctx context.Context, st *DataStream) {
			defer close(serveDone)
			_ = st.Send(ctx, []byte("hello"))
			<-ctx.Done()
		}, nil
	}
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	t.Cleanup(s.Close)

	c, err := client.Dial(ctx, hs.URL, nil)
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
		"session_id": "session:ttl", "block_id": "block:b", "data_ref_id": "terminal", "subprotocol": rex.DataProtocol,
	}, &tk); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(tk.Ticket)
	ws, _, err := websocket.Dial(ctx, "ws"+hs.URL[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok, keepMS, _, ok := termstream.ParseWelcome(msg)
	if !ok || keepMS != 60 {
		t.Fatalf("welcome ok=%v keepMS=%d, want 60", ok, keepMS)
	}
	_, data, err := ws.Read(ctx)
	if err != nil || string(data) != "hello" {
		t.Fatalf("first read = %q, %v", data, err)
	}
	// Abrupt drop starts the 60ms grace timer.
	ws.CloseNow()

	// Wait for DataSource context cancellation when grace TTL expires.
	select {
	case <-serveDone:
	case <-ctx.Done():
		t.Fatal("timed out waiting for grace TTL expiry to cancel DataSource")
	}

	s.mu.Lock()
	remaining := len(s.streams)
	s.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("s.streams has %d entries after TTL expiry, want 0", remaining)
	}

	_, err = c.Terminals.Resume(ctx, tok, 5)
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnknownTicket {
		t.Fatalf("RESUME after TTL expiry: err = %v, want RejectUnknownTicket", err)
	}
}

func TestResumeSmallBufferExactBoundaryAndLiveBackpressure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	burst := bytes.Repeat([]byte("0123456789abcdef"), 256) // 4096 bytes (64x the 64-byte ring!)
	sendBoundary := make(chan struct{})
	boundarySent := make(chan struct{})
	sendEvict := make(chan struct{})
	evictSent := make(chan struct{})
	serveDone := make(chan struct{})

	s := New()
	s.streamBufCap = 64
	s.Handle("session.attach", func(ctx context.Context, c *Client, p json.RawMessage) (any, error) {
		s.Attach(c, "session:buf")
		return map[string]any{"client_id": c.ID}, nil
	})
	s.Data = func(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error) {
		return func(ctx context.Context, st *DataStream) {
			defer close(serveDone)
			// Phase 1: send 4096 bytes while client is connected; backpressure must deliver all 4096 bytes.
			if err := st.Send(ctx, burst); err != nil {
				t.Errorf("send burst: %v", err)
				return
			}
			// Phase 2: while detached, send exactly 64 bytes (cap == 64 -> oldest == 4096, exact boundary!).
			select {
			case <-sendBoundary:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, bytes.Repeat([]byte("B"), 64)); err != nil {
				t.Errorf("send boundary: %v", err)
				return
			}
			close(boundarySent)
			// Phase 3: while detached again, send 65 bytes (oldest == 4161 > 4160 -> evicted by 1 byte!).
			select {
			case <-sendEvict:
			case <-ctx.Done():
				return
			}
			if err := st.Send(ctx, bytes.Repeat([]byte("E"), 65)); err != nil {
				t.Errorf("send evict: %v", err)
				return
			}
			close(evictSent)
			<-ctx.Done()
		}, nil
	}
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	t.Cleanup(s.Close)

	c, err := client.Dial(ctx, hs.URL, nil)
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
		"session_id": "session:buf", "block_id": "block:b", "data_ref_id": "terminal", "subprotocol": rex.DataProtocol,
	}, &tk); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(tk.Ticket)
	ws1, _, err := websocket.Dial(ctx, "ws"+hs.URL[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws1.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws1.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok1, _, _, ok := termstream.ParseWelcome(msg)
	if !ok {
		t.Fatalf("HELLO reply = %x", msg)
	}

	// Read all 4096 bytes from the connected burst.
	var gotBurst []byte
	for len(gotBurst) < len(burst) {
		_, frame, err := ws1.Read(ctx)
		if err != nil {
			t.Fatalf("burst read at %d/%d: %v", len(gotBurst), len(burst), err)
		}
		gotBurst = append(gotBurst, frame...)
	}
	if !bytes.Equal(gotBurst, burst) {
		t.Fatal("live burst bytes mismatch")
	}
	ws1.CloseNow()

	// Wait for exact-cap 64 bytes during disconnect (oldest == 4096).
	close(sendBoundary)
	select {
	case <-boundarySent:
	case <-ctx.Done():
		t.Fatal("timed out waiting for boundary send")
	}

	// Exact boundary consumed == oldest (4096) MUST succeed and replay all 64 bytes!
	ws2, _, err := websocket.Dial(ctx, "ws"+hs.URL[len("http"):]+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataProtocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws2.Write(ctx, websocket.MessageBinary, termstream.Resume(tok1, uint64(len(burst)))); err != nil {
		t.Fatal(err)
	}
	_, msg2, err := ws2.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok2, _, _, ok := termstream.ParseWelcome(msg2)
	if !ok {
		t.Fatalf("exact boundary RESUME reply = %x, want WELCOME", msg2)
	}
	var gotB []byte
	for len(gotB) < 64 {
		_, frame, err := ws2.Read(ctx)
		if err != nil {
			t.Fatalf("boundary replay read: %v", err)
		}
		gotB = append(gotB, frame...)
	}
	if !bytes.Equal(gotB, bytes.Repeat([]byte("B"), 64)) {
		t.Fatalf("boundary replay = %q", gotB)
	}
	ws2.CloseNow()

	// Now send 65 bytes while detached -> oldest == 4161, so consumed == 4160 is evicted by 1 byte!
	close(sendEvict)
	select {
	case <-evictSent:
	case <-ctx.Done():
		t.Fatal("timed out waiting for evict send")
	}

	_, err = c.Terminals.Resume(ctx, tok2, uint64(len(burst)+64))
	var rej *client.RejectError
	if !errors.As(err, &rej) || rej.Reason != termstream.RejectUnavailable {
		t.Fatalf("evicted-by-1-byte RESUME: err = %v, want RejectUnavailable (0x03)", err)
	}
	select {
	case <-serveDone:
	case <-ctx.Done():
		t.Fatal("timed out waiting for DataSource exit after evicted RESUME")
	}
}

func TestResumeNoGoroutineLeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s := New()
	s.streamKeep = 30 * time.Millisecond
	s.Handle("session.attach", func(ctx context.Context, c *Client, p json.RawMessage) (any, error) {
		s.Attach(c, "session:leak")
		return map[string]any{"client_id": c.ID}, nil
	})
	doneCh := make(chan struct{}, 32)
	s.Data = func(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error) {
		return func(ctx context.Context, st *DataStream) {
			defer func() { doneCh <- struct{}{} }()
			_ = st.Send(ctx, []byte("ping"))
			<-ctx.Done()
		}, nil
	}
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	t.Cleanup(s.Close)

	c, err := client.Dial(ctx, hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Call(ctx, "session.attach", nil, nil); err != nil {
		t.Fatal(err)
	}

	// Warm up one cycle so stdlib/httptest pools settle before taking baseline.
	st0, err := c.Terminal(ctx, "session:leak", "block:b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st0.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st0.Close(); err != nil {
		t.Fatal(err)
	}
	<-doneCh

	runtime.GC()
	baseline := runtime.NumGoroutine()

	const cycles = 12
	for i := 0; i < cycles; i++ {
		var tk struct {
			Ticket string `json:"ticket"`
		}
		if err := c.Call(ctx, "data.connect", map[string]any{
			"session_id": "session:leak", "block_id": "block:b", "data_ref_id": "terminal", "subprotocol": rex.DataProtocol,
		}, &tk); err != nil {
			t.Fatal(err)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(tk.Ticket)
		ws, _, err := websocket.Dial(ctx, "ws"+hs.URL[len("http"):]+"/api/data", &websocket.DialOptions{
			Subprotocols: []string{rex.DataProtocol},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := ws.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
			t.Fatal(err)
		}
		_, msg, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, _, ok := termstream.ParseWelcome(msg)
		if !ok {
			t.Fatalf("welcome = %x", msg)
		}
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
		ws.CloseNow()

		if i%2 == 0 {
			// Half the cycles resume and cleanly close with 1000.
			st, err := c.Terminals.Resume(ctx, tok, 4)
			if err != nil {
				t.Fatalf("cycle %d resume: %v", i, err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
		}
		// Wait for DataSource goroutine to terminate (either via 1000 close or 30ms grace TTL).
		select {
		case <-doneCh:
		case <-ctx.Done():
			t.Fatalf("cycle %d DataSource did not exit", i)
		}
	}

	s.mu.Lock()
	left := len(s.streams)
	s.mu.Unlock()
	if left != 0 {
		t.Fatalf("s.streams has %d leaked entries", left)
	}

	// Wait for runtime goroutines to return near baseline (condition poll, no fixed sleep).
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		cur := runtime.NumGoroutine()
		if cur <= baseline+4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("possible goroutine leak: baseline=%d current=%d after %d cycles", baseline, cur, cycles)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestByteRingReusesWriterBufferAcrossWrap(t *testing.T) {
	r := newByteRing(8)
	r.write([]byte("abcdef"))
	chunk := r.readChunk(nil, 1, 5)
	r.write([]byte("ghijk"))
	if string(chunk) != "bcdef" {
		t.Fatalf("writer buffer changed while sending: %q", chunk)
	}
	next := r.readChunk(chunk, 6, 4)
	if string(next) != "ghij" || &next[0] != &chunk[0] {
		t.Fatalf("expected ghij in reused buffer, got %q", next)
	}
}

func TestStreamWakeupWithMultipleWaiters(t *testing.T) {
	var rs resumableStream
	rs.mu.Lock()
	defer rs.mu.Unlock()
	first, second := rs.waitLocked(), rs.waitLocked()
	rs.wakeLocked()
	rs.wakeLocked()
	for _, ch := range []<-chan struct{}{first, second} {
		select {
		case <-ch:
		default:
			t.Error("waiter missed broadcast")
		}
	}
	select {
	case <-rs.waitLocked():
		t.Error("new waiter received stale wakeup")
	default:
	}
}
