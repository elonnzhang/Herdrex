package server

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

const (
	defaultStreamKeep   = 60 * time.Second
	defaultStreamBufCap = 2 << 20 // 2 MiB per resumable terminal stream
	ringInitialCap      = 4 << 10
)

var errStreamClosed = errors.New("data stream closed")

// byteRing is a bounded circular buffer that tracks absolute stream byte
// offsets. While len(buf) < cap it grows linearly up to cap; once full it
// overwrites the oldest bytes starting at head.
type byteRing struct {
	cap   int
	buf   []byte
	head  int
	total uint64
}

func newByteRing(capacity int) byteRing {
	if capacity < 1 {
		capacity = defaultStreamBufCap
	}
	return byteRing{cap: capacity}
}

func (r *byteRing) oldest() uint64 {
	return r.total - uint64(len(r.buf))
}

func (r *byteRing) write(p []byte) {
	if len(p) == 0 {
		return
	}
	r.total += uint64(len(p))
	if r.cap <= 0 {
		return
	}
	if len(p) >= r.cap {
		if cap(r.buf) < r.cap {
			r.buf = make([]byte, r.cap)
		} else {
			r.buf = r.buf[:r.cap]
		}
		copy(r.buf, p[len(p)-r.cap:])
		r.head = 0
		return
	}
	if len(r.buf)+len(p) <= r.cap {
		if len(r.buf)+len(p) > cap(r.buf) {
			nextCap := max(cap(r.buf)*2, ringInitialCap)
			nextCap = max(nextCap, len(r.buf)+len(p))
			nextCap = min(nextCap, r.cap)
			grown := make([]byte, len(r.buf), nextCap)
			copy(grown, r.buf)
			r.buf = grown
		}
		r.buf = append(r.buf, p...)
		return
	}
	if len(r.buf) < r.cap {
		oldLen := len(r.buf)
		if cap(r.buf) < r.cap {
			full := make([]byte, r.cap)
			copy(full, r.buf)
			r.buf = full
		} else {
			r.buf = r.buf[:r.cap]
		}
		free := r.cap - oldLen
		copy(r.buf[oldLen:], p[:free])
		rem := p[free:]
		copy(r.buf, rem)
		r.head = len(rem)
		return
	}
	first := min(len(p), r.cap-r.head)
	copy(r.buf[r.head:], p[:first])
	if first < len(p) {
		copy(r.buf, p[first:])
	}
	r.head = (r.head + len(p)) % r.cap
}

// readChunk copies up to maxLen bytes starting at offset into dst,
// allocating a new buffer when dst has insufficient capacity.
// The returned slice may share dst's backing array and is valid until
// that storage is reused or modified.
// Caller must ensure r.oldest() <= offset <= r.total.
func (r *byteRing) readChunk(dst []byte, offset uint64, maxLen int) []byte {
	if offset >= r.total || maxLen <= 0 {
		return nil
	}
	avail := r.total - offset
	n := int(min(avail, uint64(maxLen)))
	skip := int(offset - r.oldest())
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	out := dst[:n]
	if len(r.buf) < r.cap {
		copy(out, r.buf[skip:skip+n])
		return out
	}
	start := (r.head + skip) % r.cap
	first := min(n, r.cap-start)
	copy(out, r.buf[start:start+first])
	if first < n {
		copy(out[first:], r.buf[:n-first])
	}
	return out
}

type connSession struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	cursor uint64
}

// resumableStream holds the state of a rex.data.terminal.v1 stream across
// WebSocket disconnects and RESUME handshakes.
//
// Lock ordering: always acquire Server.mu before resumableStream.mu.
type resumableStream struct {
	server    *Server
	principal string
	clientID  string
	sessionID string
	nonce     uint64

	streamCtx    context.Context
	streamCancel context.CancelFunc

	mu          sync.Mutex
	token       [16]byte
	ring        byteRing
	notify      chan struct{}
	active      *connSession
	eof         bool // backend called st.Close or serve returned
	terminated  bool // stream is permanently closed
	closeCode   int
	closeReason string
	graceTimer  *time.Timer
	graceGen    uint64
}

func (s *Server) keepDuration() time.Duration {
	if s.streamKeep > 0 {
		return s.streamKeep
	}
	return defaultStreamKeep
}

func (s *Server) keepMillis() uint32 {
	ms := s.keepDuration().Milliseconds()
	if ms < 1 {
		return 1
	}
	return uint32(ms)
}

func (s *Server) bufCap() int {
	if s.streamBufCap > 0 {
		return s.streamBufCap
	}
	return defaultStreamBufCap
}

func newResumableStream(s *Server, token [16]byte, nonce uint64, principal, clientID, sessionID string) *resumableStream {
	streamCtx, streamCancel := context.WithCancel(context.Background())
	return &resumableStream{
		server:       s,
		principal:    principal,
		clientID:     clientID,
		sessionID:    sessionID,
		nonce:        nonce,
		streamCtx:    streamCtx,
		streamCancel: streamCancel,
		token:        token,
		ring:         newByteRing(s.bufCap()),
	}
}

// Only allocate a broadcast channel when a reader is caught up or a
// producer needs space. Both check their condition under rs.mu.
func (rs *resumableStream) waitLocked() <-chan struct{} {
	if rs.notify == nil {
		rs.notify = make(chan struct{})
	}
	return rs.notify
}

func (rs *resumableStream) wakeLocked() {
	if rs.notify != nil {
		close(rs.notify)
		rs.notify = nil
	}
}

func (rs *resumableStream) stopGraceLocked() {
	rs.graceGen++
	if rs.graceTimer != nil {
		rs.graceTimer.Stop()
		rs.graceTimer = nil
	}
}

func (rs *resumableStream) startGraceLocked() {
	rs.stopGraceLocked()
	gen := rs.graceGen
	rs.graceTimer = time.AfterFunc(rs.server.keepDuration(), func() {
		rs.onGraceExpired(gen)
	})
}

func (rs *resumableStream) send(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rs.mu.Lock()
	if rs.terminated || rs.eof {
		rs.mu.Unlock()
		return errStreamClosed
	}
	if len(p) == 0 {
		rs.mu.Unlock()
		return nil
	}
	chunkLimit := min(termstream.MaxFrame, max(rs.ring.cap/2, 1))
	for len(p) > 0 {
		if rs.terminated || rs.eof {
			rs.mu.Unlock()
			return errStreamClosed
		}
		if rs.active == nil {
			// Detached in grace window: buffer without blocking, dropping
			// oldest bytes cleanly if the ring overflows.
			rs.ring.write(p)
			rs.wakeLocked()
			rs.mu.Unlock()
			return nil
		}
		n := min(len(p), chunkLimit)
		if rs.ring.total-rs.active.cursor+uint64(n) > uint64(rs.ring.cap) {
			ch := rs.waitLocked()
			rs.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			case <-rs.streamCtx.Done():
				return errStreamClosed
			}
			rs.mu.Lock()
			continue
		}
		rs.ring.write(p[:n])
		rs.wakeLocked()
		p = p[n:]
	}
	rs.mu.Unlock()
	return nil
}

// closeFromBackend ends the stream from the DataSource side. If a client is
// currently attached, the writer flushes all bytes sent prior to Close before
// delivering the WebSocket close frame.
func (rs *resumableStream) closeFromBackend(code int, reason string) {
	rs.server.mu.Lock()
	rs.mu.Lock()
	rs.removeFromServerLocked()
	if !rs.eof && !rs.terminated {
		rs.eof = true
		rs.closeCode = code
		rs.closeReason = reason
		rs.streamCancel()
		if rs.active == nil {
			rs.terminated = true
			rs.stopGraceLocked()
			rs.ring.buf = nil
		}
		rs.wakeLocked()
	}
	rs.mu.Unlock()
	rs.server.mu.Unlock()
}

// onServeDone runs when the DataSource goroutine returns.
func (rs *resumableStream) onServeDone() {
	rs.server.mu.Lock()
	rs.mu.Lock()
	rs.removeFromServerLocked()
	if !rs.eof && !rs.terminated {
		rs.eof = true
		rs.closeCode = int(websocket.StatusNormalClosure)
		rs.closeReason = ""
	}
	if rs.active == nil {
		rs.terminated = true
		rs.stopGraceLocked()
		rs.ring.buf = nil
	}
	rs.streamCancel()
	rs.wakeLocked()
	rs.mu.Unlock()
	rs.server.mu.Unlock()
}

// removeFromServerLocked removes rs from s.streams. Caller must hold s.mu and rs.mu.
func (rs *resumableStream) removeFromServerLocked() {
	if cur, ok := rs.server.streams[rs.token]; ok && cur == rs {
		delete(rs.server.streams, rs.token)
	}
}

func (rs *resumableStream) removeFromServer() {
	rs.server.mu.Lock()
	rs.mu.Lock()
	rs.removeFromServerLocked()
	rs.mu.Unlock()
	rs.server.mu.Unlock()
}

func (rs *resumableStream) onGraceExpired(gen uint64) {
	rs.server.mu.Lock()
	rs.mu.Lock()
	if rs.graceGen != gen || rs.active != nil || rs.terminated {
		rs.mu.Unlock()
		rs.server.mu.Unlock()
		return
	}
	rs.removeFromServerLocked()
	rs.terminated = true
	rs.graceTimer = nil
	rs.ring.buf = nil
	rs.streamCancel()
	rs.wakeLocked()
	rs.mu.Unlock()
	rs.server.mu.Unlock()
}

// detachConn handles a WebSocket disconnect for sess. When normalClose is true
// (WebSocket status 1000), the stream ends immediately; otherwise it enters
// the grace window so the client can RESUME.
func (rs *resumableStream) detachConn(sess *connSession, normalClose bool) {
	rs.server.mu.Lock()
	rs.mu.Lock()
	if rs.active != sess {
		rs.mu.Unlock()
		rs.server.mu.Unlock()
		return
	}
	rs.active = nil
	if normalClose || rs.terminated || rs.eof {
		rs.removeFromServerLocked()
		rs.terminated = true
		rs.stopGraceLocked()
		rs.ring.buf = nil
		rs.streamCancel()
	} else {
		rs.startGraceLocked()
	}
	rs.wakeLocked()
	rs.mu.Unlock()
	rs.server.mu.Unlock()
	sess.cancel()
}

// serveConn pumps frames from rs.ring starting at sess.cursor to sess.conn and
// reads control/close frames from the client until the connection ends.
func (rs *resumableStream) serveConn(sess *connSession) {
	// Private to this writer: a RESUME can replace it during a socket write.
	var chunk []byte
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			_, _, err := sess.conn.Read(sess.ctx)
			if err != nil {
				rs.detachConn(sess, websocket.CloseStatus(err) == websocket.StatusNormalClosure)
				return
			}
			// Rex terminal data protocol ignores client data frames after handshake.
		}
	}()
	defer func() {
		sess.cancel()
		sess.conn.CloseNow()
		<-readDone
	}()

	for {
		rs.mu.Lock()
		if rs.active != sess {
			rs.mu.Unlock()
			return
		}
		if rs.terminated {
			code, reason := rs.closeCode, rs.closeReason
			rs.active = nil
			rs.ring.buf = nil
			rs.mu.Unlock()
			if code != 0 {
				sess.conn.Close(websocket.StatusCode(code), reason)
			}
			return
		}
		if sess.cursor < rs.ring.oldest() {
			rs.active = nil
			rs.terminated = true
			rs.ring.buf = nil
			rs.streamCancel()
			rs.wakeLocked()
			rs.mu.Unlock()
			rs.removeFromServer()
			sess.conn.Close(websocket.StatusCode(rex.CloseReconnectRequired), "stream buffer overrun")
			return
		}
		if sess.cursor < rs.ring.total {
			chunk = rs.ring.readChunk(chunk, sess.cursor, termstream.MaxFrame)
			rs.mu.Unlock()

			wctx, wcancel := context.WithTimeout(sess.ctx, 5*time.Second)
			err := sess.conn.Write(wctx, websocket.MessageBinary, chunk)
			wcancel()
			if err != nil {
				rs.detachConn(sess, websocket.CloseStatus(err) == websocket.StatusNormalClosure)
				return
			}

			rs.mu.Lock()
			if rs.active != sess {
				rs.mu.Unlock()
				return
			}
			sess.cursor += uint64(len(chunk))
			rs.wakeLocked()
			rs.mu.Unlock()
			continue
		}
		if rs.eof {
			code, reason := rs.closeCode, rs.closeReason
			rs.active = nil
			rs.terminated = true
			rs.ring.buf = nil
			rs.streamCancel()
			rs.mu.Unlock()
			sess.conn.Close(websocket.StatusCode(code), reason)
			return
		}
		ch := rs.waitLocked()
		rs.mu.Unlock()

		select {
		case <-ch:
		case <-sess.ctx.Done():
			rs.detachConn(sess, false)
			return
		}
	}
}

// attachResume validates a RESUME handshake and attaches a new connSession,
// rotating the reconnect token. On rejection, rejectReason is non-zero.
func (s *Server) attachResume(rCtx context.Context, conn *websocket.Conn, pkey string, token [16]byte, consumed uint64) (rs *resumableStream, sess *connSession, newToken [16]byte, rejectReason byte, rejectCode websocket.StatusCode) {
	rand.Read(newToken[:])

	var oldSess *connSession
	s.mu.Lock()
	rs, ok := s.streams[token]
	if !ok || rs.principal != pkey {
		s.mu.Unlock()
		return nil, nil, [16]byte{}, termstream.RejectUnknownTicket, websocket.StatusPolicyViolation
	}
	rs.mu.Lock()
	if rs.terminated || rs.eof || rs.token != token {
		rs.mu.Unlock()
		s.mu.Unlock()
		return nil, nil, [16]byte{}, termstream.RejectUnknownTicket, websocket.StatusPolicyViolation
	}
	if consumed > rs.ring.total || consumed < rs.ring.oldest() {
		// Invalid offset rejects and ends the stream per Rex protocol.
		delete(s.streams, token)
		rs.terminated = true
		rs.stopGraceLocked()
		oldSess = rs.active
		rs.active = nil
		rs.ring.buf = nil
		rs.streamCancel()
		rs.wakeLocked()
		reason := byte(termstream.RejectUnavailable)
		code := websocket.StatusPolicyViolation
		if consumed > rs.ring.total {
			reason = termstream.RejectMalformed
			code = websocket.StatusProtocolError
		}
		rs.mu.Unlock()
		s.mu.Unlock()
		if oldSess != nil {
			oldSess.cancel()
			oldSess.conn.CloseNow()
		}
		return nil, nil, [16]byte{}, reason, code
	}

	delete(s.streams, token)
	rs.token = newToken
	s.streams[newToken] = rs
	rs.stopGraceLocked()
	oldSess = rs.active
	sctx, scancel := context.WithCancel(rCtx)
	sess = &connSession{
		conn:   conn,
		ctx:    sctx,
		cancel: scancel,
		cursor: consumed,
	}
	rs.active = sess
	rs.wakeLocked()
	rs.mu.Unlock()
	s.mu.Unlock()

	if oldSess != nil {
		oldSess.cancel()
		oldSess.conn.CloseNow()
	}
	return rs, sess, newToken, 0, 0
}

// cancelSessionStreamsLocked terminates all resumable streams belonging to
// (clientID, sessionID). Caller must hold s.mu.
func (s *Server) cancelSessionStreamsLocked(clientID, sessionID string) {
	if clientID == "" || sessionID == "" {
		return
	}
	for tok, rs := range s.streams {
		if rs.clientID != clientID || rs.sessionID != sessionID {
			continue
		}
		delete(s.streams, tok)
		rs.mu.Lock()
		rs.terminated = true
		rs.closeCode = rex.CloseProviderCanceled
		rs.closeReason = "session detached"
		rs.stopGraceLocked()
		if rs.active == nil {
			rs.ring.buf = nil
		}
		rs.streamCancel()
		rs.wakeLocked()
		rs.mu.Unlock()
	}
}

// Close cancels all active and grace-window resumable terminal data streams.
func (s *Server) Close() {
	var active []*connSession
	s.mu.Lock()
	for tok, rs := range s.streams {
		delete(s.streams, tok)
		rs.mu.Lock()
		rs.terminated = true
		rs.stopGraceLocked()
		if rs.active != nil {
			active = append(active, rs.active)
			rs.active = nil
		}
		rs.ring.buf = nil
		rs.streamCancel()
		rs.wakeLocked()
		rs.mu.Unlock()
	}
	s.mu.Unlock()
	for _, sess := range active {
		sess.cancel()
		sess.conn.CloseNow()
	}
}
