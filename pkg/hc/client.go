package hc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	initialCredit       uint32 = 1 << 20   // 1 MiB initial credit per stream channel
	creditStep          uint32 = 256 << 10 // replenish after 256 KiB consumed
	maxPutBytes                = 8 << 20   // herdr-core terminal.put 8 MiB raw limit
	maxHelloLine               = 1 << 20   // 1 MiB cap on initial hello JSON line
	maxSlotBytes               = 4 << 20   // 4 MiB buffered per stream channel
	maxSlotFrames              = 4096      // max queued frames per stream channel
	maxCoalesceBytes           = 64 << 10  // coalesce small adjacent KindData chunks up to 64 KiB
	maxUnclaimedSlots          = 64        // cap on pre-created unclaimed slots during opening
	maxClosedChEntries         = 4096      // cap on closed-channel tombstones
	defaultWriteTimeout        = 10 * time.Second
)

// Dialer opens a raw bidirectional stream to herdr-core (a Unix socket or
// `hc connect` stdin/stdout pipe).
type Dialer func(ctx context.Context) (io.ReadWriteCloser, error)

// UnixDialer dials a local herdr-core Unix domain socket.
func UnixDialer(socket string) Dialer {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
}

type cmdPipe struct {
	cmd  *exec.Cmd
	inW  *os.File
	outR *os.File
	done chan error
	once sync.Once
	err  error
}

func (p *cmdPipe) Read(b []byte) (int, error)  { return p.outR.Read(b) }
func (p *cmdPipe) Write(b []byte) (int, error) { return p.inW.Write(b) }
func (p *cmdPipe) Close() error {
	p.once.Do(func() {
		_ = p.inW.Close()
		_ = p.outR.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		p.err = <-p.done
		var exit *exec.ExitError
		if errors.As(p.err, &exit) { // it ended because Close ended it
			p.err = nil
		}
	})
	return p.err
}

// CommandDialer connects by spawning `hc connect [--session <session>]`.
func CommandDialer(hcBin, session string) Dialer {
	if hcBin == "" {
		hcBin = "hc"
	}
	return ExecDialer(func() *exec.Cmd {
		args := []string{"connect"}
		if session != "" {
			args = append(args, "--session", session)
		}
		return exec.Command(hcBin, args...)
	})
}

// ExecDialer connects through the stdin and stdout of the process newCmd
// returns, such as hc connect run over ssh. Its stdin and stdout must be unset.
func ExecDialer(newCmd func() *exec.Cmd) Dialer {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		inR, inW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			return nil, err
		}
		cmd := newCmd()
		cmd.Stdin = inR
		cmd.Stdout = outW
		cmd.WaitDelay = time.Second
		if err := cmd.Start(); err != nil {
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
			return nil, err
		}
		_ = inR.Close()
		_ = outW.Close()
		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()
		return &cmdPipe{cmd: cmd, inW: inW, outR: outR, done: done}, nil
	}
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type streamSlot struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []Frame
	bytes   int
	claimed bool
	closed  bool
	err     error
}

func newStreamSlot() *streamSlot {
	s := &streamSlot{}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *streamSlot) push(f Frame) {
	s.mu.Lock()
	if !s.closed {
		if f.Kind == KindResize && len(s.queue) > 0 && s.queue[len(s.queue)-1].Kind == KindResize {
			prev := s.queue[len(s.queue)-1]
			s.bytes += len(f.Payload) - len(prev.Payload)
			s.queue[len(s.queue)-1] = f
			s.cond.Broadcast()
			s.mu.Unlock()
			return
		}
		if f.Kind == KindData && len(s.queue) > 0 && s.queue[len(s.queue)-1].Kind == KindData {
			if s.bytes+len(f.Payload) > maxSlotBytes {
				s.closed = true
				s.err = errors.New("hc: stream buffer overflow")
				s.cond.Broadcast()
				s.mu.Unlock()
				return
			}
			prev := s.queue[len(s.queue)-1].Payload
			if len(prev)+len(f.Payload) <= maxCoalesceBytes {
				merged := make([]byte, len(prev)+len(f.Payload))
				copy(merged, prev)
				copy(merged[len(prev):], f.Payload)
				s.queue[len(s.queue)-1].Payload = merged
				s.bytes += len(f.Payload)
				s.cond.Broadcast()
				s.mu.Unlock()
				return
			}
		}
		if f.Kind != KindClose && (len(s.queue) >= maxSlotFrames || s.bytes+len(f.Payload) > maxSlotBytes) {
			s.closed = true
			s.err = errors.New("hc: stream buffer overflow")
			s.cond.Broadcast()
			s.mu.Unlock()
			return
		}
		s.queue = append(s.queue, f)
		s.bytes += len(f.Payload)
		if f.Kind == KindClose {
			s.closed = true
		}
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *streamSlot) fail(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		if err == nil {
			err = io.EOF
		}
		s.err = err
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *streamSlot) pop(ctx context.Context) (Frame, error) {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.queue) == 0 {
		if s.closed {
			if s.err != nil {
				return Frame{}, s.err
			}
			return Frame{}, io.EOF
		}
		if ctx.Err() != nil {
			return Frame{}, ctx.Err()
		}
		s.cond.Wait()
	}
	f := s.queue[0]
	s.queue[0] = Frame{}
	s.queue = s.queue[1:]
	s.bytes -= len(f.Payload)
	if len(s.queue) == 0 {
		s.queue = s.queue[:0]
		s.bytes = 0
	}
	return f, nil
}

// Conn is one multiplexed framed connection to herdr-core.
type Conn struct {
	Hello HelloResult

	rwc       io.ReadWriteCloser
	br        *bufio.Reader
	wlock     chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error

	mu       sync.Mutex
	nextID   uint64
	pending  map[uint64]chan rpcResponse
	streams  map[uint32]*streamSlot
	opening  int
	closedCh map[uint32]struct{}
	closed   bool
	err      error
}

func readLineBounded(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > limit {
			return nil, fmt.Errorf("%w: hello line exceeds %d bytes", ErrFrameTooLarge, limit)
		}
		line = append(line, frag...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// DialConn opens a framed connection and completes the hello handshake.
func DialConn(ctx context.Context, dial Dialer) (*Conn, error) {
	rwc, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = rwc.Close() })
	helloLine, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      0,
		Method:  "hello",
		Params:  HelloParams{Generation: 1, Framed: true},
	})
	if err != nil {
		stop()
		_ = rwc.Close()
		return nil, err
	}
	if _, err := rwc.Write(append(helloLine, '\n')); err != nil {
		stop()
		_ = rwc.Close()
		return nil, fmt.Errorf("hc hello write: %w", err)
	}
	// Keep this bufio.Reader for all subsequent binary frames so buffered bytes
	// after the hello newline are never lost.
	br := bufio.NewReaderSize(rwc, 64<<10)
	line, err := readLineBounded(br, maxHelloLine)
	if !stop() {
		_ = rwc.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = rwc.Close()
		return nil, fmt.Errorf("hc hello read: %w", err)
	}
	var resp rpcResponse
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		_ = rwc.Close()
		return nil, fmt.Errorf("hc hello decode: %w", err)
	}
	if resp.Error != nil {
		resp.Error.parseKind()
		_ = rwc.Close()
		return nil, resp.Error
	}
	var hr HelloResult
	if len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, &hr); err != nil {
			_ = rwc.Close()
			return nil, fmt.Errorf("hc hello result: %w", err)
		}
	}
	c := &Conn{
		Hello:    hr,
		rwc:      rwc,
		br:       br,
		wlock:    make(chan struct{}, 1),
		done:     make(chan struct{}),
		pending:  map[uint64]chan rpcResponse{},
		streams:  map[uint32]*streamSlot{},
		closedCh: map[uint32]struct{}{},
	}
	go c.readLoop()
	return c, nil
}

func (c *Conn) closeRWC() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.rwc.Close()
	})
	return c.closeErr
}

func (c *Conn) closedErr() error {
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return io.EOF
}

func (c *Conn) markClosedChLocked(ch uint32) {
	if len(c.closedCh) >= maxClosedChEntries {
		c.closedCh = map[uint32]struct{}{}
	}
	c.closedCh[ch] = struct{}{}
}

func (c *Conn) beginOpen() {
	c.mu.Lock()
	c.opening++
	c.mu.Unlock()
}

func (c *Conn) endOpen() {
	var orphans []uint32
	c.mu.Lock()
	if c.opening > 0 {
		c.opening--
	}
	if c.opening == 0 {
		for ch, slot := range c.streams {
			if !slot.claimed {
				delete(c.streams, ch)
				c.markClosedChLocked(ch)
				orphans = append(orphans, ch)
				slot.fail(io.EOF)
			}
		}
	}
	c.mu.Unlock()
	if len(orphans) > 0 {
		go func() {
			for _, ch := range orphans {
				_ = c.sendFrame(Frame{Channel: ch, Kind: KindClose})
			}
		}()
	}
}

func (c *Conn) releaseUnclaimedSlot(ch uint32) {
	c.mu.Lock()
	slot := c.streams[ch]
	if slot == nil || !slot.claimed {
		delete(c.streams, ch)
		c.markClosedChLocked(ch)
	} else {
		slot = nil
	}
	c.mu.Unlock()
	if slot != nil {
		slot.fail(io.EOF)
	}
}

func (c *Conn) readLoop() {
	var readErr error
	for {
		f, err := ReadFrame(c.br)
		if err != nil {
			readErr = err
			break
		}
		if f.Channel == 0 {
			if f.Kind == KindData {
				var resp rpcResponse
				if json.Unmarshal(f.Payload, &resp) == nil {
					if resp.Error != nil {
						resp.Error.parseKind()
					}
					c.mu.Lock()
					ch := c.pending[resp.ID]
					delete(c.pending, resp.ID)
					c.mu.Unlock()
					if ch != nil {
						ch <- resp
					} else if resp.Error == nil && len(resp.Result) > 0 {
						// Late reply for a canceled attach/subscribe call: close the
						// opened channel so core stops streaming to an orphaned slot.
						var opened struct {
							Channel uint32 `json:"channel"`
						}
						if json.Unmarshal(resp.Result, &opened) == nil && opened.Channel != 0 {
							c.releaseUnclaimedSlot(opened.Channel)
							go func(ch uint32) {
								_ = c.sendFrame(Frame{Channel: ch, Kind: KindClose})
							}(opened.Channel)
						}
					}
				}
			}
			continue
		}
		// Pre-create a slot only while an attach/subscribe RPC is in flight so
		// early frames arriving before the channel-0 reply are buffered, while
		// frames for closed or unknown channels are dropped cleanly.
		c.mu.Lock()
		if _, wasClosed := c.closedCh[f.Channel]; wasClosed {
			if f.Kind == KindClose {
				delete(c.closedCh, f.Channel)
			}
			c.mu.Unlock()
			continue
		}
		slot := c.streams[f.Channel]
		if slot == nil && !c.closed && c.opening > 0 {
			unclaimed := 0
			for _, s := range c.streams {
				if !s.claimed {
					unclaimed++
				}
			}
			if unclaimed < max(maxUnclaimedSlots, c.opening*4) {
				slot = newStreamSlot()
				c.streams[f.Channel] = slot
			}
		}
		c.mu.Unlock()
		if slot != nil {
			slot.push(f)
		}
	}
	c.mu.Lock()
	c.closed = true
	c.err = readErr
	pending := c.pending
	c.pending = map[uint64]chan rpcResponse{}
	streams := c.streams
	c.streams = map[uint32]*streamSlot{}
	c.mu.Unlock()

	for _, ch := range pending {
		close(ch)
	}
	for _, s := range streams {
		s.fail(readErr)
	}
	_ = c.closeRWC()
	close(c.done)
}

func (c *Conn) sendFrame(f Frame) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultWriteTimeout)
	defer cancel()
	return c.sendFrameCtx(ctx, f)
}

func (c *Conn) sendFrameCtx(ctx context.Context, f Frame) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case c.wlock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.closedErr()
	}
	defer func() { <-c.wlock }()

	if c.Closed() {
		return c.closedErr()
	}
	type writeDeadliner interface {
		SetWriteDeadline(time.Time) error
	}
	wd, hasWD := c.rwc.(writeDeadliner)
	var wmu sync.Mutex
	writeDone := false
	var stopCancel func() bool
	if hasWD {
		if dl, ok := ctx.Deadline(); ok {
			_ = wd.SetWriteDeadline(dl)
		}
	}
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, func() {
			wmu.Lock()
			defer wmu.Unlock()
			if writeDone {
				return
			}
			if hasWD {
				_ = wd.SetWriteDeadline(time.Now())
			} else {
				_ = c.closeRWC()
			}
		})
	}
	err := WriteFrame(c.rwc, f)
	if stopCancel != nil {
		stopCancel()
	}
	wmu.Lock()
	writeDone = true
	if hasWD && err == nil {
		_ = wd.SetWriteDeadline(time.Time{})
	}
	wmu.Unlock()
	if err != nil {
		_ = c.closeRWC()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (c *Conn) claimSlot(ch uint32) (*streamSlot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		if c.err != nil {
			return nil, c.err
		}
		return nil, io.EOF
	}
	delete(c.closedCh, ch)
	slot := c.streams[ch]
	if slot == nil {
		slot = newStreamSlot()
		c.streams[ch] = slot
	}
	slot.claimed = true
	return slot, nil
}

func (c *Conn) releaseSlot(ch uint32) {
	c.mu.Lock()
	slot := c.streams[ch]
	delete(c.streams, ch)
	c.markClosedChLocked(ch)
	c.mu.Unlock()
	if slot != nil {
		slot.fail(io.EOF)
	}
}

// Call invokes one JSON-RPC method on channel 0 and decodes result into out.
func (c *Conn) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	if c.closed {
		err := c.err
		c.mu.Unlock()
		if err != nil {
			return err
		}
		return io.EOF
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	if err := c.sendFrameCtx(ctx, Frame{Channel: 0, Kind: KindData, Payload: payload}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			c.mu.Lock()
			err := c.err
			c.mu.Unlock()
			if err != nil {
				return err
			}
			return io.EOF
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 && string(bytes.TrimSpace(resp.Result)) != "null" {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	}
}

// Closed reports whether the underlying framed connection has ended.
func (c *Conn) Closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Close closes the underlying transport.
func (c *Conn) Close() error {
	err := c.closeRWC()
	<-c.done
	return err
}

// StreamEvent is one item received from an AttachStream.
type StreamEvent struct {
	Kind   uint8  // KindData, KindResize, KindFacts, KindClose
	Data   []byte // KindData or KindFacts
	Cols   uint16 // KindResize
	Rows   uint16 // KindResize
	Reason string // KindClose
}

// AttachStream is a live multiplexed terminal stream opened via terminal.attach.
type AttachStream struct {
	conn           *Conn
	channel        uint32
	slot           *streamSlot
	AutomaticInput bool
	ResizeNotify   bool

	creditMu sync.Mutex
	consumed uint32
	closeOne sync.Once
}

// Next reads the next event from the terminal stream and automatically
// replenishes flow-control credit as KindData bytes are consumed.
func (s *AttachStream) Next(ctx context.Context) (StreamEvent, error) {
	for {
		f, err := s.slot.pop(ctx)
		if err != nil {
			return StreamEvent{}, err
		}
		switch f.Kind {
		case KindData:
			s.addConsumed(uint32(len(f.Payload)))
			return StreamEvent{Kind: KindData, Data: f.Payload}, nil
		case KindResize:
			cols, rows, ok := DecodeResize(f.Payload)
			if !ok {
				continue
			}
			return StreamEvent{Kind: KindResize, Cols: cols, Rows: rows}, nil
		case KindFacts:
			return StreamEvent{Kind: KindFacts, Data: f.Payload}, nil
		case KindClose:
			return StreamEvent{Kind: KindClose, Reason: string(f.Payload)}, nil
		}
	}
}

func (s *AttachStream) addConsumed(n uint32) {
	if n == 0 {
		return
	}
	s.creditMu.Lock()
	s.consumed += n
	var grant uint32
	if s.consumed >= creditStep {
		grant = s.consumed
		s.consumed = 0
	}
	s.creditMu.Unlock()
	if grant > 0 {
		_ = s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindCredit, Payload: EncodeCredit(grant)})
	}
}

// WriteData sends raw interactive terminal input bytes immediately (0 ms delay).
func (s *AttachStream) WriteData(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindData, Payload: data})
}

// WriteAutomaticInput sends automatic terminal emulator query replies.
func (s *AttachStream) WriteAutomaticInput(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	kind := KindData
	if s.AutomaticInput {
		kind = KindAutomaticInput
	}
	return s.conn.sendFrame(Frame{Channel: s.channel, Kind: kind, Payload: data})
}

// Resize sends a RESIZE frame (cols, rows) to the core.
func (s *AttachStream) Resize(cols, rows uint16) error {
	return s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindResize, Payload: EncodeResize(cols, rows)})
}

// Focus sends a FOCUS frame (true focused, false unfocused).
func (s *AttachStream) Focus(focused bool) error {
	return s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindFocus, Payload: EncodeFocus(focused)})
}

// SendFacts sends viewer facts JSON on the attach channel.
func (s *AttachStream) SendFacts(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindFacts, Payload: b})
}

// ConnClosed reports whether the stream's underlying framed connection ended.
func (s *AttachStream) ConnClosed() bool {
	return s.conn.Closed()
}

// Close detaches the terminal stream cleanly.
func (s *AttachStream) Close() error {
	var err error
	s.closeOne.Do(func() {
		err = s.conn.sendFrame(Frame{Channel: s.channel, Kind: KindClose})
		s.conn.releaseSlot(s.channel)
	})
	return err
}

// EventStream reads JSON-line events from an events.subscribe channel.
type EventStream struct {
	Seq       uint64
	Terminals []Terminal

	conn     *Conn
	channel  uint32
	slot     *streamSlot
	buf      []byte
	consumed uint32
	closeOne sync.Once
}

// Next returns the next parsed Event from the subscription channel.
func (e *EventStream) Next(ctx context.Context) (Event, error) {
	for {
		if idx := bytes.IndexByte(e.buf, '\n'); idx >= 0 {
			line := bytes.TrimSpace(e.buf[:idx])
			e.buf = e.buf[idx+1:]
			if len(e.buf) == 0 {
				if cap(e.buf) > 64<<10 {
					e.buf = nil
				} else {
					e.buf = e.buf[:0]
				}
			}
			if len(line) == 0 {
				continue
			}
			var ev Event
			if err := json.Unmarshal(line, &ev); err != nil {
				return Event{}, fmt.Errorf("hc event decode: %w", err)
			}
			ev.Raw = bytes.Clone(line)
			return ev, nil
		}
		f, err := e.slot.pop(ctx)
		if err != nil {
			return Event{}, err
		}
		switch f.Kind {
		case KindData:
			if len(f.Payload) > 0 {
				e.consumed += uint32(len(f.Payload))
				if e.consumed >= creditStep {
					grant := e.consumed
					e.consumed = 0
					_ = e.conn.sendFrame(Frame{Channel: e.channel, Kind: KindCredit, Payload: EncodeCredit(grant)})
				}
			}
			if len(e.buf)+len(f.Payload) > MaxFrame {
				return Event{}, ErrFrameTooLarge
			}
			e.buf = append(e.buf, f.Payload...)
		case KindClose:
			return Event{}, io.EOF
		}
	}
}

// Close unsubscribes and closes the event channel.
func (e *EventStream) Close() error {
	var err error
	e.closeOne.Do(func() {
		err = e.conn.sendFrame(Frame{Channel: e.channel, Kind: KindClose})
		e.conn.releaseSlot(e.channel)
	})
	return err
}

// Client is a reconnecting high-level client for herdr-core (hc).
type Client struct {
	Dial Dialer

	dialMu sync.Mutex
	mu     sync.Mutex
	conn   *Conn
	closed bool
}

// NewClient constructs a Client using dial.
func NewClient(dial Dialer) *Client {
	return &Client{Dial: dial}
}

// NewSocketClient constructs a Client dialing a local herdr-core Unix socket.
func NewSocketClient(socket string) *Client {
	return NewClient(UnixDialer(socket))
}

func (c *Client) ensureConn(ctx context.Context) (*Conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("hc: client closed")
	}
	if c.conn != nil && !c.conn.Closed() {
		conn := c.conn
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()

	c.dialMu.Lock()
	defer c.dialMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("hc: client closed")
	}
	if c.conn != nil && !c.conn.Closed() {
		conn := c.conn
		c.mu.Unlock()
		return conn, nil
	}
	old := c.conn
	c.mu.Unlock()

	conn, err := DialConn(ctx, c.Dial)
	if err != nil {
		if old != nil && old.Closed() {
			_ = old.Close()
		}
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close()
		return nil, errors.New("hc: client closed")
	}
	old = c.conn
	c.conn = conn
	c.mu.Unlock()
	if old != nil && old != conn {
		_ = old.Close()
	}
	return conn, nil
}

func (c *Client) withConnRetry(ctx context.Context, fn func(*Conn) error) error {
	conn, err := c.ensureConn(ctx)
	if err != nil {
		return err
	}
	err = fn(conn)
	if err != nil && conn.Closed() && ctx.Err() == nil {
		if _, ok := errors.AsType[*RPCError](err); !ok {
			conn2, derr := c.ensureConn(ctx)
			if derr == nil {
				return fn(conn2)
			}
		}
	}
	return err
}

// Close closes the shared connection if open.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// Hello returns the core's HelloResult, connecting if needed.
func (c *Client) Hello(ctx context.Context) (HelloResult, error) {
	conn, err := c.ensureConn(ctx)
	if err != nil {
		return HelloResult{}, err
	}
	return conn.Hello, nil
}

// Call invokes an arbitrary JSON-RPC method, reconnecting once if the cached
// connection was already broken.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	return c.withConnRetry(ctx, func(conn *Conn) error {
		return conn.Call(ctx, method, params, out)
	})
}

// List returns live terminals (or all terminals when all is true) and machines.
func (c *Client) List(ctx context.Context, all bool) (ListResult, error) {
	return c.ListWithParams(ctx, ListParams{All: all})
}

// ListWithParams returns terminals and machines filtered by p.
func (c *Client) ListWithParams(ctx context.Context, p ListParams) (ListResult, error) {
	var r ListResult
	err := c.Call(ctx, "terminal.list", p, &r)
	return r, err
}

// Machines lists remote machines configured in herdr-core.
func (c *Client) Machines(ctx context.Context) ([]Machine, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, "machine.list", map[string]any{}, &raw); err != nil {
		return nil, err
	}
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, "[") {
		var list []Machine
		return list, json.Unmarshal(raw, &list)
	}
	var res MachinesResult
	return res.Machines, json.Unmarshal(raw, &res)
}

// Get fetches one terminal's facts.
func (c *Client) Get(ctx context.Context, terminal string) (Terminal, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, "terminal.get", map[string]any{"terminal": terminal}, &raw); err != nil {
		return Terminal{}, err
	}
	var wrap struct {
		Terminal *Terminal `json:"terminal"`
	}
	if json.Unmarshal(raw, &wrap) == nil && wrap.Terminal != nil {
		return *wrap.Terminal, nil
	}
	var t Terminal
	return t, json.Unmarshal(raw, &t)
}

// Run starts a new terminal.
func (c *Client) Run(ctx context.Context, p RunParams) (RunResult, error) {
	var r RunResult
	err := c.Call(ctx, "terminal.run", p, &r)
	return r, err
}

// Kill ends a terminal's program.
func (c *Client) Kill(ctx context.Context, terminal string) error {
	return c.Call(ctx, "terminal.kill", map[string]any{"terminal": terminal}, nil)
}

// Remove deletes a finished terminal record from herdr-core (terminal.rm).
func (c *Client) Remove(ctx context.Context, terminal string) (string, error) {
	var r RemoveResult
	err := c.Call(ctx, "terminal.rm", map[string]any{"terminal": terminal}, &r)
	return r.Removed, err
}

// SetLabels applies key=value labels (key= removes a label).
func (c *Client) SetLabels(ctx context.Context, terminal string, kvs ...string) error {
	if len(kvs) == 0 {
		return nil
	}
	m := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			m[k] = v
		}
	}
	if len(m) == 0 {
		return nil
	}
	return c.Call(ctx, "terminal.label", map[string]any{
		"terminal": terminal,
		"labels":   m,
	}, nil)
}

// Read reads a terminal's screen plus optional lines of history.
func (c *Client) Read(ctx context.Context, terminal string, lines int) (string, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, "terminal.read", ReadParams{Terminal: terminal, Lines: lines}, &raw); err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, `"`) {
		var str string
		return str, json.Unmarshal(raw, &str)
	}
	var res ReadResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	return res.Body(), nil
}

// Put writes bytes beside a live terminal (local or remote) and returns its
// path on that terminal's machine. Files up to 8 MiB are supported.
func (c *Client) Put(ctx context.Context, terminal, name string, data []byte) (string, error) {
	if len(data) > maxPutBytes {
		return "", fmt.Errorf("hc: file %q (%d bytes) exceeds 8 MiB terminal.put limit", name, len(data))
	}
	var r PutResult
	err := c.Call(ctx, "terminal.put", PutParams{
		Terminal: terminal,
		Name:     name,
		Data:     base64.StdEncoding.EncodeToString(data),
	}, &r)
	return r.Path, err
}

// DocGet reads a core document by name.
func (c *Client) DocGet(ctx context.Context, name, on string) (DocGetResult, error) {
	var r DocGetResult
	err := c.Call(ctx, "doc.get", DocGetParams{Name: name, On: on}, &r)
	return r, err
}

// DocSet writes a core document with optimistic CAS version check.
func (c *Client) DocSet(ctx context.Context, p DocSetParams) (DocSetResult, error) {
	var r DocSetResult
	err := c.Call(ctx, "doc.set", p, &r)
	return r, err
}

// Exec runs one program locally or on a remote machine (p.On) without a
// terminal, decoding base64 stdout/stderr per herdr-core's machine.exec schema.
func (c *Client) Exec(ctx context.Context, p ExecParams) (ExecResult, error) {
	var wire struct {
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Code      *int   `json:"code"`
		Signal    *int   `json:"signal"`
		Truncated bool   `json:"truncated"`
		TimedOut  bool   `json:"timed_out"`
		MS        uint64 `json:"ms"`
	}
	if err := c.Call(ctx, "machine.exec", p, &wire); err != nil {
		return ExecResult{}, err
	}
	stdout, err := base64.StdEncoding.DecodeString(wire.Stdout)
	if err != nil {
		return ExecResult{}, fmt.Errorf("hc machine.exec stdout decode: %w", err)
	}
	stderr, err := base64.StdEncoding.DecodeString(wire.Stderr)
	if err != nil {
		return ExecResult{}, fmt.Errorf("hc machine.exec stderr decode: %w", err)
	}
	return ExecResult{
		Stdout:    stdout,
		Stderr:    stderr,
		Code:      wire.Code,
		Signal:    wire.Signal,
		Truncated: wire.Truncated,
		TimedOut:  wire.TimedOut,
		MS:        wire.MS,
	}, nil
}

// Attach opens a live terminal stream channel on the framed connection.
func (c *Client) Attach(ctx context.Context, p AttachParams) (*AttachStream, error) {
	var stream *AttachStream
	err := c.withConnRetry(ctx, func(conn *Conn) error {
		conn.beginOpen()
		defer conn.endOpen()

		var res AttachResult
		if err := conn.Call(ctx, "terminal.attach", p, &res); err != nil {
			return err
		}
		if res.Channel == 0 {
			return errors.New("hc: terminal.attach returned no channel")
		}
		slot, err := conn.claimSlot(res.Channel)
		if err != nil {
			return err
		}
		if err := conn.sendFrameCtx(ctx, Frame{
			Channel: res.Channel,
			Kind:    KindCredit,
			Payload: EncodeCredit(initialCredit),
		}); err != nil {
			_ = conn.sendFrame(Frame{Channel: res.Channel, Kind: KindClose})
			conn.releaseSlot(res.Channel)
			return err
		}
		stream = &AttachStream{
			conn:           conn,
			channel:        res.Channel,
			slot:           slot,
			AutomaticInput: res.AutomaticInput,
			ResizeNotify:   res.ResizeNotifications,
		}
		return nil
	})
	return stream, err
}

// Subscribe opens a live event stream on the framed connection.
func (c *Client) Subscribe(ctx context.Context, p SubscribeParams) (*EventStream, error) {
	var stream *EventStream
	err := c.withConnRetry(ctx, func(conn *Conn) error {
		conn.beginOpen()
		defer conn.endOpen()

		var res SubscribeResult
		if err := conn.Call(ctx, "events.subscribe", p, &res); err != nil {
			return err
		}
		if res.Channel == 0 {
			return errors.New("hc: events.subscribe returned no channel")
		}
		slot, err := conn.claimSlot(res.Channel)
		if err != nil {
			return err
		}
		if err := conn.sendFrameCtx(ctx, Frame{
			Channel: res.Channel,
			Kind:    KindCredit,
			Payload: EncodeCredit(initialCredit),
		}); err != nil {
			_ = conn.sendFrame(Frame{Channel: res.Channel, Kind: KindClose})
			conn.releaseSlot(res.Channel)
			return err
		}
		stream = &EventStream{
			Seq:       res.Seq,
			Terminals: res.Terminals,
			conn:      conn,
			channel:   res.Channel,
			slot:      slot,
		}
		return nil
	})
	return stream, err
}

// Ping verifies connectivity to herdr-core within a short timeout.
func (c *Client) Ping(ctx context.Context) (HelloResult, error) {
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c.mu.Lock()
	hadConn := c.conn != nil && !c.conn.Closed()
	c.mu.Unlock()
	conn, err := c.ensureConn(pctx)
	if err != nil {
		return HelloResult{}, err
	}
	if hadConn {
		var raw json.RawMessage
		if err := c.Call(pctx, "machine.list", map[string]any{}, &raw); err != nil {
			return HelloResult{}, err
		}
		return c.Hello(pctx)
	}
	return conn.Hello, nil
}
