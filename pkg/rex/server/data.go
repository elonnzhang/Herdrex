package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

const (
	ticketTTL = 60 * time.Second
	// maxUploadFrame is the most one frame of an upload stream carries. Rex
	// appends the frames, so this only bounds a single message.
	maxUploadFrame = 32 << 20
)

// DataRequest is a data.connect payload.
type DataRequest struct {
	SessionID   string `json:"session_id"`
	BlockID     string `json:"block_id"`
	DataRefID   string `json:"data_ref_id"`
	Subprotocol string `json:"subprotocol"`
}

type ticket struct {
	client  *Client
	req     DataRequest
	sub     string // the subprotocol the connection must use; "" for data.connect's
	serve   func(ctx context.Context, st *DataStream)
	upload  func(ctx context.Context, st *UploadStream)
	expires time.Time
}

// DataStream is an accepted data connection, after the WELCOME. Whatever is
// sent is the stream; the server closes the connection when the serving
// function returns, unless it closed it first.
type DataStream struct {
	Client  *Client // the control connection that asked for the ticket
	Request DataRequest
	Nonce   uint64 // the nonce of the stream's Rex messages

	conn *websocket.Conn
	mu   sync.Mutex
	rs   *resumableStream
}

// Send writes the next bytes of the stream, in frames of at most 64 KiB.
func (st *DataStream) Send(ctx context.Context, p []byte) error {
	if st.rs != nil {
		return st.rs.send(ctx, p)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for len(p) > 0 {
		n := min(len(p), termstream.MaxFrame)
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := st.conn.Write(wctx, websocket.MessageBinary, p[:n])
		cancel()
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// Close ends the connection with a close code, such as rex.CloseBlockClosed.
func (st *DataStream) Close(code int, reason string) {
	if st.rs != nil {
		st.rs.closeFromBackend(code, reason)
		return
	}
	st.conn.Close(websocket.StatusCode(code), reason)
}

// UploadStream is an accepted data connection that the client writes to,
// after the WELCOME. The handshake is the one of data.connect: a HELLO with
// the ticket that UploadTicket issued, then a WELCOME. Read returns the next
// message the client sent; the frames carry the bytes in order, so the
// caller appends them until the size it expects has arrived. It returns an
// error once the client closed the connection. On a ref that data.connect
// opened, an empty message is the end of the client's input, and the block
// ends its own output with EndOutput.
type UploadStream struct {
	Client  *Client // the control connection that asked for the ticket
	Request DataRequest
	Nonce   uint64 // the nonce of the stream's Rex messages

	conn *websocket.Conn
}

// Read returns the next message the client sent, or the error that ended the
// connection.
func (st *UploadStream) Read(ctx context.Context) ([]byte, error) {
	_, data, err := st.conn.Read(ctx)
	return data, err
}

// EndOutput tells the client the block sends nothing more: an empty
// message, as a rex.data.bytes.v1 half-close.
func (st *UploadStream) EndOutput(ctx context.Context) error {
	return st.conn.Write(ctx, websocket.MessageBinary, nil)
}

// Close ends the connection with a close code, such as 1000 once the bytes
// have all arrived.
func (st *UploadStream) Close(code int, reason string) {
	st.conn.Close(websocket.StatusCode(code), reason)
}

// UploadTicket issues a ticket for a data connection that carries bytes to
// the server, used by methods such as com.superlogical.terminal.upload_begin.
// The connection must use subprotocol sub; serve runs after the handshake
// returns, and the server closes the connection when it returns. The ticket
// works once, within the same time as data.connect's.
func (s *Server) UploadTicket(c *Client, sub string, serve func(ctx context.Context, st *UploadStream)) (string, int, error) {
	return s.UploadTicketSession(c, "", sub, serve)
}

// UploadTicketSession issues a session-scoped upload ticket that is revoked
// if c detaches from sid.
func (s *Server) UploadTicketSession(c *Client, sid, sub string, serve func(ctx context.Context, st *UploadStream)) (string, int, error) {
	if sub == "" {
		return "", 0, errors.New("upload ticket needs a subprotocol")
	}
	t := s.newTicket(c, DataRequest{SessionID: sid, Subprotocol: sub}, nil, serve, sub)
	return t.Ticket, t.ExpiresInMS, nil
}

// DownloadTicket issues a ticket for a server-to-client data connection, used
// by methods such as com.superlogical.terminal.download_begin.
func (s *Server) DownloadTicket(c *Client, sub string, serve func(ctx context.Context, st *DataStream)) (string, int, error) {
	return s.DownloadTicketSession(c, "", sub, serve)
}

// DownloadTicketSession issues a session-scoped download ticket that is
// revoked if c detaches from sid.
func (s *Server) DownloadTicketSession(c *Client, sid, sub string, serve func(ctx context.Context, st *DataStream)) (string, int, error) {
	if sub == "" {
		return "", 0, errors.New("download ticket needs a subprotocol")
	}
	t := s.newTicket(c, DataRequest{SessionID: sid, Subprotocol: sub}, serve, nil, sub)
	return t.Ticket, t.ExpiresInMS, nil
}

type DataTicket struct {
	Ticket      string `json:"ticket"`
	ExpiresInMS int    `json:"expires_in_ms"`
}

func (s *Server) newTicket(c *Client, r DataRequest, serve func(context.Context, *DataStream), upload func(context.Context, *UploadStream), sub string) DataTicket {
	var raw [16]byte
	rand.Read(raw[:])
	now := time.Now()
	s.mu.Lock()
	if !now.Before(s.ticketSweep) {
		maps.DeleteFunc(s.tickets, func(_ string, item ticket) bool { return !now.Before(item.expires) })
		s.ticketSweep = now.Add(ticketTTL)
	}
	s.tickets[string(raw[:])] = ticket{
		client: c, req: r, sub: sub, serve: serve, upload: upload,
		expires: now.Add(ticketTTL),
	}
	s.mu.Unlock()
	return DataTicket{Ticket: base64.RawURLEncoding.EncodeToString(raw[:]), ExpiresInMS: int(ticketTTL.Milliseconds())}
}

// dataConnect issues a ticket for a data connection to a block. The caller
// must be attached to the block's session.
func (s *Server) dataConnect(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
	var r DataRequest
	if err := decode(payload, &r); err != nil {
		return nil, err
	}
	return s.IssueDataTicket(ctx, c, r)
}

func (s *Server) IssueDataTicket(ctx context.Context, c *Client, r DataRequest) (DataTicket, error) {
	if !c.Attached(r.SessionID) {
		return DataTicket{}, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	if r.Subprotocol == rex.DataBytesProtocol && s.Uploads != nil {
		serve, err := s.Uploads(ctx, c, r)
		if err != nil {
			return DataTicket{}, err
		}
		if serve != nil {
			return s.newTicket(c, r, nil, serve, rex.DataBytesProtocol), nil
		}
	}
	if s.Data == nil {
		return DataTicket{}, rex.NewError(rex.CodeNotFound, "block has no data source "+r.DataRefID, 404)
	}
	serve, err := s.Data(ctx, c, r)
	if err != nil {
		return DataTicket{}, err
	}
	if r.Subprotocol != "" && r.Subprotocol != rex.DataProtocol {
		return DataTicket{}, rex.NewError(rex.CodeBadRequest, "unsupported subprotocol "+r.Subprotocol, 400)
	}
	return s.newTicket(c, r, serve, nil, rex.DataProtocol), nil
}

func (s *Server) redeem(t [16]byte) (ticket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, ok := s.tickets[string(t[:])]
	delete(s.tickets, string(t[:])) // a ticket works once, even if refused
	if !ok || time.Now().After(tk.expires) {
		return ticket{}, false
	}
	return tk, true
}

func reject(conn *websocket.Conn, reason byte, code websocket.StatusCode) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn.Write(ctx, websocket.MessageBinary, termstream.Reject(reason))
	conn.Close(code, "data handshake rejected")
}

func (s *Server) serveData(w http.ResponseWriter, r *http.Request) {
	if !trustedHost(w, r) {
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{rex.DataProtocol, rex.DataBytesProtocol}, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	sub := conn.Subprotocol()
	if sub != rex.DataProtocol && sub != rex.DataBytesProtocol {
		reject(conn, termstream.RejectSubprotocol, websocket.StatusProtocolError)
		return
	}
	hctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	typ, msg, err := conn.Read(hctx)
	cancel()
	if err != nil || typ != websocket.MessageBinary {
		reject(conn, termstream.RejectMalformed, websocket.StatusProtocolError)
		return
	}
	if hello, ok := termstream.ParseHello(msg); ok {
		s.serveDataHello(r, conn, sub, hello)
		return
	}
	if tok, consumed, ok := termstream.ParseResume(msg); ok {
		s.serveDataResume(r, conn, sub, tok, consumed)
		return
	}
	reject(conn, termstream.RejectMalformed, websocket.StatusProtocolError)
}

func (s *Server) serveDataHello(r *http.Request, conn *websocket.Conn, sub string, hello [16]byte) {
	tk, ok := s.redeem(hello)
	if !ok {
		reject(conn, termstream.RejectUnknownTicket, websocket.StatusPolicyViolation)
		return
	}
	pkey := principalKey(s.principalOf(r))
	if tk.client != nil && pkey != principalKey(tk.client.Principal()) {
		reject(conn, termstream.RejectUnknownTicket, websocket.StatusPolicyViolation)
		return
	}
	if tk.sub != "" && sub != tk.sub {
		reject(conn, termstream.RejectSubprotocol, websocket.StatusProtocolError)
		return
	}
	var token [16]byte
	rand.Read(token[:])
	var nb [8]byte
	rand.Read(nb[:])
	nonce := binary.LittleEndian.Uint64(nb[:]) | 1 // never zero
	if tk.upload != nil {
		conn.SetReadLimit(maxUploadFrame)
		st := &UploadStream{Client: tk.client, Request: tk.req, Nonce: nonce, conn: conn}
		if conn.Write(r.Context(), websocket.MessageBinary, termstream.Welcome(token, 0, nonce)) != nil {
			return
		}
		tk.upload(r.Context(), st)
		return
	}
	if sub != rex.DataProtocol {
		st := &DataStream{
			Client: tk.client, Request: tk.req,
			Nonce: nonce,
			conn:  conn,
		}
		ctx := conn.CloseRead(r.Context()) // answers pings, ignores client messages
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.Write(wctx, websocket.MessageBinary, termstream.Welcome(token, 0, st.Nonce))
		wcancel()
		if err != nil {
			return
		}
		tk.serve(ctx, st)
		return
	}

	var clientID string
	if tk.client != nil {
		clientID = tk.client.ID
	}
	rs := newResumableStream(s, token, nonce, pkey, clientID, tk.req.SessionID)
	sctx, scancel := context.WithCancel(r.Context())
	sess := &connSession{
		conn:   conn,
		ctx:    sctx,
		cancel: scancel,
		cursor: 0,
	}
	rs.active = sess
	s.mu.Lock()
	if s.streams == nil {
		s.streams = map[[16]byte]*resumableStream{}
	}
	s.streams[token] = rs
	s.mu.Unlock()

	wctx, wcancel := context.WithTimeout(sess.ctx, 5*time.Second)
	err := conn.Write(wctx, websocket.MessageBinary, termstream.Welcome(token, s.keepMillis(), nonce))
	wcancel()

	s.mu.Lock()
	rs.mu.Lock()
	if err != nil && rs.active == sess {
		rs.removeFromServerLocked()
		rs.active = nil
		rs.terminated = true
		rs.stopGraceLocked()
		rs.ring.buf = nil
		rs.streamCancel()
		rs.wakeLocked()
		rs.mu.Unlock()
		s.mu.Unlock()
		scancel()
		return
	}
	shouldStart := !rs.terminated
	stillActive := err == nil && rs.active == sess
	rs.mu.Unlock()
	s.mu.Unlock()

	if shouldStart {
		st := &DataStream{
			Client:  tk.client,
			Request: tk.req,
			Nonce:   nonce,
			rs:      rs,
		}
		go func() {
			defer rs.onServeDone()
			tk.serve(rs.streamCtx, st)
		}()
	}
	if !stillActive {
		scancel()
		return
	}
	rs.serveConn(sess)
}

func (s *Server) serveDataResume(r *http.Request, conn *websocket.Conn, sub string, tok [16]byte, consumed uint64) {
	if sub != rex.DataProtocol {
		reject(conn, termstream.RejectSubprotocol, websocket.StatusProtocolError)
		return
	}
	pkey := principalKey(s.principalOf(r))
	rs, sess, newToken, reason, code := s.attachResume(r.Context(), conn, pkey, tok, consumed)
	if reason != 0 {
		reject(conn, reason, code)
		return
	}
	wctx, wcancel := context.WithTimeout(sess.ctx, 5*time.Second)
	err := conn.Write(wctx, websocket.MessageBinary, termstream.Welcome(newToken, s.keepMillis(), rs.nonce))
	wcancel()
	if err != nil {
		rs.detachConn(sess, false)
		return
	}
	rs.serveConn(sess)
}
