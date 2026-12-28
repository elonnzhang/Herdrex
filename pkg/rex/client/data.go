package client

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// RejectError is a data handshake the server refused.
type RejectError struct{ Reason byte }

func (e *RejectError) Error() string {
	return fmt.Sprintf("data handshake rejected: reason %02x", e.Reason)
}

// Stream is a block's terminal stream.
type Stream struct {
	// Token resumes the stream; KeepMillis is how long the server keeps it
	// after a disconnect.
	Token      [16]byte
	KeepMillis uint32
	Nonce      uint64

	ws       *websocket.Conn
	dec      *termstream.Decoder
	consumed atomic.Uint64
}

// Consumed reports the total number of stream bytes received so far, for use
// with Conn.ResumeTerminal.
func (s *Stream) Consumed() uint64 { return s.consumed.Load() }

// Stream opens the terminal stream of a block. Equivalent to Conn.Terminal.
func (s TerminalClient) Stream(ctx context.Context, sessionID, blockID string) (*Stream, error) {
	return s.c.Terminal(ctx, sessionID, blockID)
}

// Resume reconnects a previously interrupted terminal stream. Equivalent to
// Conn.ResumeTerminal.
func (s TerminalClient) Resume(ctx context.Context, token [16]byte, consumed uint64) (*Stream, error) {
	return s.c.ResumeTerminal(ctx, token, consumed)
}

// Terminal opens the terminal stream of a block. The connection must be
// attached to the block's session with session.attach or session.bootstrap.
func (c *Conn) Terminal(ctx context.Context, sessionID, blockID string) (*Stream, error) {
	var t struct {
		Ticket string `json:"ticket"`
	}
	err := c.Call(ctx, "data.connect",
		map[string]any{
			"session_id":  sessionID,
			"block_id":    blockID,
			"data_ref_id": "terminal",
			"subprotocol": rex.DataProtocol,
		}, &t)
	if err != nil {
		return nil, err
	}
	raw, err := decodeTicket(t.Ticket)
	if err != nil {
		return nil, err
	}
	return c.openTerminal(ctx, termstream.Hello(raw), 0)
}

// ResumeTerminal resumes an interrupted terminal stream using the token from
// the prior Stream.Token and the byte offset from Stream.Consumed.
func (c *Conn) ResumeTerminal(ctx context.Context, token [16]byte, consumed uint64) (*Stream, error) {
	return c.openTerminal(ctx, termstream.Resume(token, consumed), consumed)
}

func (c *Conn) openTerminal(ctx context.Context, handshake []byte, consumed uint64) (*Stream, error) {
	ws, token, keepMillis, nonce, err := c.dialData(ctx, rex.DataProtocol, handshake)
	if err != nil {
		return nil, err
	}
	s := &Stream{
		Token:      token,
		KeepMillis: keepMillis,
		Nonce:      nonce,
		ws:         ws,
		dec:        termstream.NewDecoder(nonce),
	}
	s.consumed.Store(consumed)
	return s, nil
}

// Read returns the next parts of the stream: program output, starting with
// the terminal snapshot, and Rex messages such as resize, theme and
// child_exited. At the end it returns a *CloseError.
func (s *Stream) Read(ctx context.Context) ([]termstream.Part, error) {
	for {
		_, msg, err := s.ws.Read(ctx)
		if err != nil {
			return nil, closeErr(err)
		}
		s.consumed.Add(uint64(len(msg)))
		if p := s.dec.Decode(msg); len(p) > 0 {
			return p, nil
		}
	}
}

// Close ends the stream; the server does not keep it for resuming.
func (s *Stream) Close() error { return s.ws.Close(websocket.StatusNormalClosure, "") }

// Upload sends the bytes from r over a rex.data.bytes.v1 stream authorized by
// ticket (such as one returned by com.superlogical.terminal.upload_begin).
func (c *Conn) Upload(ctx context.Context, ticket string, r io.Reader) (int64, error) {
	raw, err := decodeTicket(ticket)
	if err != nil {
		return 0, err
	}
	ws, _, _, _, err := c.dialData(ctx, rex.DataBytesProtocol, termstream.Hello(raw))
	if err != nil {
		return 0, err
	}
	defer ws.CloseNow()

	buf := make([]byte, termstream.MaxFrame)
	var written int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := ws.Write(ctx, websocket.MessageBinary, buf[:n]); err != nil {
				return written, closeErr(err)
			}
			written += int64(n)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return written, rerr
		}
	}
	if err := ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		if ce, ok := errors.AsType[websocket.CloseError](err); ok && ce.Code == websocket.StatusNormalClosure {
			return written, nil
		}
		// Peer may have already closed normally right after receiving the last byte.
		if errors.Is(err, io.EOF) {
			return written, nil
		}
		return written, closeErr(err)
	}
	return written, nil
}

// SendData copies r to a block over the rex.data.bytes.v1 stream that
// ticket opens, as a client sends a dropped item to the drop: ref of a
// block's send: an empty message ends the input. It returns nil once the
// block ended the stream with ok, and a *CloseError for any other code.
func (c *Conn) SendData(ctx context.Context, ticket string, r io.Reader) error {
	raw, err := decodeTicket(ticket)
	if err != nil {
		return err
	}
	ws, _, _, _, err := c.dialData(ctx, rex.DataBytesProtocol, termstream.Hello(raw))
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	// Read while writing, so a block that ends the stream early is seen; it
	// sends nothing but the empty message that ends its output.
	ended := make(chan error, 1)
	go func() {
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				ended <- closeErr(err)
				return
			}
		}
	}()
	buf := make([]byte, termstream.MaxFrame)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := ws.Write(ctx, websocket.MessageBinary, buf[:n]); err != nil {
				ws.CloseNow()
				return streamEnd(<-ended)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := ws.Write(ctx, websocket.MessageBinary, nil); err != nil {
		ws.CloseNow()
		return streamEnd(<-ended)
	}
	return streamEnd(<-ended)
}

// streamEnd is nil for a stream that ended with ok, and err otherwise.
func streamEnd(err error) error {
	if ce, ok := errors.AsType[*CloseError](err); ok && ce.Code == rex.CloseNormal {
		return nil
	}
	return err
}

// Download receives bytes from a rex.data.bytes.v1 stream authorized by ticket
// (such as one returned by com.superlogical.terminal.download_begin) and writes
// them to w.
func (c *Conn) Download(ctx context.Context, ticket string, w io.Writer) (int64, error) {
	raw, err := decodeTicket(ticket)
	if err != nil {
		return 0, err
	}
	ws, _, _, _, err := c.dialData(ctx, rex.DataBytesProtocol, termstream.Hello(raw))
	if err != nil {
		return 0, err
	}
	defer ws.CloseNow()

	var total int64
	for {
		_, msg, err := ws.Read(ctx)
		if err != nil {
			ce := closeErr(err)
			var closeError *CloseError
			if errors.As(ce, &closeError) && closeError.Code == rex.CloseNormal {
				return total, nil
			}
			return total, ce
		}
		if len(msg) > 0 {
			n, werr := w.Write(msg)
			total += int64(n)
			if werr != nil {
				return total, werr
			}
		}
	}
}

func decodeTicket(ticket string) ([16]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(raw) != 16 {
		return [16]byte{}, fmt.Errorf("data ticket %q is not 16 bytes of base64url", ticket)
	}
	return [16]byte(raw), nil
}

func (c *Conn) dialData(ctx context.Context, subprotocol string, handshake []byte) (*websocket.Conn, [16]byte, uint32, uint64, error) {
	ws, _, err := websocket.Dial(ctx, c.base+"/api/data", &websocket.DialOptions{
		HTTPClient: c.http, Subprotocols: []string{subprotocol},
	})
	if err != nil {
		return nil, [16]byte{}, 0, 0, err
	}
	ws.SetReadLimit(rex.MaxMessageBytes) // frames should be 64 KiB at most; allow more
	if err := ws.Write(ctx, websocket.MessageBinary, handshake); err != nil {
		ws.CloseNow()
		return nil, [16]byte{}, 0, 0, err
	}
	_, msg, err := ws.Read(ctx)
	if err != nil {
		ws.CloseNow()
		return nil, [16]byte{}, 0, 0, closeErr(err)
	}
	if r, ok := termstream.ParseReject(msg); ok {
		ws.CloseNow()
		return nil, [16]byte{}, 0, 0, &RejectError{r}
	}
	token, keepMillis, nonce, ok := termstream.ParseWelcome(msg)
	if !ok {
		ws.CloseNow()
		return nil, [16]byte{}, 0, 0, fmt.Errorf("data handshake: first message is % x", msg[:min(len(msg), 8)])
	}
	return ws, token, keepMillis, nonce, nil
}
