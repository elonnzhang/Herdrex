package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

const (
	defaultCols    = 80
	defaultRows    = 24
	defaultCellW   = 8
	defaultCellH   = 16
	hubIdleTimeout = 30 * time.Second
	viewerQueue    = 4096 // output chunks buffered per viewer before it must reconnect
)

// A sessionHub is the control mode connection to one tmux session, shared by
// every viewer of that session's panes.
type sessionHub struct {
	b    *Backend
	sid  string
	conn tmuxctl.SessionStreamConn

	mu     sync.Mutex
	refs   int
	idle   *time.Timer
	closed bool
}

type noticeKind int

const (
	noticeTheme noticeKind = iota
	noticeRaw
	noticeClosed
)

type notice struct {
	kind  noticeKind
	theme map[string]any
	raw   []byte
}

// A chunk is output of the pane, or its new size when resize is set.
type chunk struct {
	data       []byte
	resize     bool
	cols, rows int
}

// A viewer is one Rex data stream of a pane.
type viewer struct {
	out     chan chunk
	notices chan notice
	over    chan struct{} // closed when out overflowed
	once    sync.Once
}

func newViewer() *viewer {
	return &viewer{out: make(chan chunk, viewerQueue), notices: make(chan notice, 16), over: make(chan struct{})}
}

// push and resized are the subscriber of the pane. They run on tmux's
// reader goroutine, so they never block: a viewer too slow to keep up is
// dropped and reconnects.
func (v *viewer) push(data []byte) {
	if len(data) == 0 { // an empty %output, which no size must be read from
		return
	}
	v.send(chunk{data: bytes.Clone(data)})
}

func (v *viewer) resized(cols, rows int) { v.send(chunk{resize: true, cols: cols, rows: rows}) }

func (v *viewer) send(c chunk) {
	select {
	case v.out <- c:
	default:
		v.once.Do(func() { close(v.over) })
	}
}

func (v *viewer) notify(n notice) {
	select {
	case v.notices <- n:
	default:
	}
}

// A paneMonitor reads a viewed pane's output once, for what the bridge
// learns from it: whether the program reports the mouse and bracketed paste,
// clipboard copies and the status of agents.
type paneMonitor struct {
	b     *Backend
	hub   *sessionHub // the control connection it reads from
	sid   string
	addr  string
	block string
	ready chan struct{}
	err   error

	mu      sync.Mutex
	refs    int
	seeded  bool
	preSeed [][]byte
	mouse   termcodec.MouseModes
	osc52   termcodec.OSC52Parser
	osc7501 osc7501Parser
	viewers map[*viewer]struct{}
	cancel  func()
}

func (m *paneMonitor) feed(data []byte) {
	m.mu.Lock()
	if !m.seeded {
		m.preSeed = append(m.preSeed, bytes.Clone(data))
		m.mu.Unlock()
		return
	}
	clips, words := m.feedLocked(data)
	m.mu.Unlock()
	m.dispatchParsed(clips, words)
}

func (m *paneMonitor) feedLocked(data []byte) (clips, words []string) {
	m.mouse.Feed(data)
	clips = m.osc52.Feed(data)
	words = m.osc7501.feed(data)
	return clips, words
}

// dispatchParsed acts on what the pane's output held: clipboard copies and
// OSC 7501 reports. It does not answer the OSC 7501 query: tmux answers the
// DA1 query programs send after it before herdrex sees either, and Claude
// Code and pi take no answer after DA1's.
func (m *paneMonitor) dispatchParsed(clips, payloads []string) {
	for _, b64 := range clips {
		m.b.emitClipboard(m.addr, m.block, b64)
	}
	for _, p := range payloads {
		m.b.paneStatus(m.addr, p)
	}
}

func (m *paneMonitor) initFromCapture(capt tmuxctl.PaneCapture, cancel func()) {
	m.mu.Lock()
	m.cancel = cancel
	m.mouse.Seed(capt.MouseAny, capt.MouseButton, capt.MouseAll, capt.MouseSGR, capt.BracketPaste)
	queued := m.preSeed
	m.preSeed = nil
	m.seeded = true
	var clips, words []string
	for _, chunk := range queued {
		c, w := m.feedLocked(chunk)
		clips = append(clips, c...)
		words = append(words, w...)
	}
	m.mu.Unlock()
	m.dispatchParsed(clips, words)
}

func (m *paneMonitor) mouseMode() termcodec.MouseMode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mouse.Mode()
}

func (m *paneMonitor) reportsBracketedPaste() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mouse.PasteEnabled()
}

func (m *paneMonitor) broadcast(n notice) {
	m.mu.Lock()
	vs := make([]*viewer, 0, len(m.viewers))
	for v := range m.viewers {
		vs = append(vs, v)
	}
	m.mu.Unlock()
	for _, v := range vs {
		v.notify(n)
	}
}

// acquireHub returns the session's hub with a reference, opening its control
// connection if needed without holding hubMu across OpenSessionStream.
func (b *Backend) acquireHub(ctx context.Context, sid string) (*sessionHub, error) {
	for {
		b.hubMu.Lock()
		if b.hubClosed {
			b.hubMu.Unlock()
			return nil, errors.New("tmux: backend closed")
		}
		if h := b.hubs[sid]; h != nil {
			h.mu.Lock()
			select {
			case <-h.conn.Done():
				h.closed = true
			default:
			}
			if !h.closed {
				h.refs++
				if h.idle != nil {
					h.idle.Stop()
					h.idle = nil
				}
				h.mu.Unlock()
				b.hubMu.Unlock()
				return h, nil
			}
			h.mu.Unlock()
			delete(b.hubs, sid)
		}
		if wait, busy := b.hubTurns[sid]; busy {
			b.hubMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		b.hubTurns[sid] = done
		b.hubMu.Unlock()

		octx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := b.D.OpenSessionStream(octx, sid)
		cancel()

		b.hubMu.Lock()
		delete(b.hubTurns, sid)
		close(done)
		if err != nil {
			b.hubMu.Unlock()
			return nil, err
		}
		if b.hubClosed {
			b.hubMu.Unlock()
			conn.Close()
			return nil, errors.New("tmux: backend closed")
		}
		h := &sessionHub{b: b, sid: sid, conn: conn, refs: 1}
		b.hubs[sid] = h
		b.hubMu.Unlock()

		go func() {
			<-conn.Done()
			b.hubMu.Lock()
			if b.hubs[sid] == h {
				delete(b.hubs, sid)
			}
			b.hubMu.Unlock()
			h.mu.Lock()
			h.closed = true
			h.mu.Unlock()
		}()
		return h, nil
	}
}

// withHub runs fn with the session's open hub, which it keeps from going
// idle meanwhile, and reports whether there was one.
func (b *Backend) withHub(sid string, fn func(*sessionHub) error) (ran bool, err error) {
	if sid == "" {
		return false, nil
	}
	b.hubMu.Lock()
	h := b.hubs[sid]
	if h == nil {
		b.hubMu.Unlock()
		return false, nil
	}
	h.mu.Lock()
	select {
	case <-h.conn.Done():
		h.closed = true
	default:
	}
	if h.closed {
		h.mu.Unlock()
		b.hubMu.Unlock()
		return false, nil
	}
	h.refs++
	if h.idle != nil {
		h.idle.Stop()
		h.idle = nil
	}
	h.mu.Unlock()
	b.hubMu.Unlock()
	defer b.releaseHub(h)
	return true, fn(h)
}

func (b *Backend) releaseHub(h *sessionHub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refs > 0 {
		h.refs--
	}
	if h.refs == 0 && !h.closed && h.idle == nil {
		h.idle = time.AfterFunc(hubIdleTimeout, func() {
			h.mu.Lock()
			if h.refs > 0 || h.closed {
				h.mu.Unlock()
				return
			}
			h.closed = true
			h.idle = nil
			h.mu.Unlock()
			b := h.b
			b.hubMu.Lock()
			if b.hubs[h.sid] == h {
				delete(b.hubs, h.sid)
			}
			b.hubMu.Unlock()
			h.conn.Close()
		})
	}
}

func (b *Backend) closeAllHubs() {
	b.hubMu.Lock()
	b.hubClosed = true
	hubs := make([]*sessionHub, 0, len(b.hubs))
	for _, h := range b.hubs {
		hubs = append(hubs, h)
	}
	b.hubs = map[string]*sessionHub{}
	b.hubMu.Unlock()
	for _, h := range hubs {
		h.mu.Lock()
		h.closed = true
		if h.idle != nil {
			h.idle.Stop()
		}
		h.mu.Unlock()
		h.conn.Close()
	}
}

// hubFor returns the open hub of the session, if any.
func (b *Backend) hubFor(sid string) *sessionHub {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	return b.hubs[sid]
}

// attachMonitor starts reading the pane's output for the bridge's own use,
// or joins the monitor that already does.
func (b *Backend) attachMonitor(ctx context.Context, h *sessionHub, addr, block string, v *viewer) (*paneMonitor, error) {
	for {
		b.hubMu.Lock()
		m := b.monitors[addr]
		if m != nil {
			// A monitor of another hub, such as the one before the
			// session's control connection was opened again, reads output
			// that no longer comes.
			if m.hub != h {
				delete(b.monitors, addr)
				m.mu.Lock()
				cancel := m.cancel
				m.cancel = nil
				m.mu.Unlock()
				b.hubMu.Unlock()
				if cancel != nil {
					cancel()
				}
				m.broadcast(notice{kind: noticeClosed})
				continue
			}
			b.hubMu.Unlock()
			select {
			case <-m.ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if m.err != nil {
				continue
			}
			b.hubMu.Lock()
			if b.monitors[addr] != m {
				b.hubMu.Unlock()
				continue
			}
			m.mu.Lock()
			m.refs++
			m.viewers[v] = struct{}{}
			m.mu.Unlock()
			b.hubMu.Unlock()
			return m, nil
		}
		m = &paneMonitor{
			b:       b,
			hub:     h,
			sid:     h.sid,
			addr:    addr,
			block:   block,
			ready:   make(chan struct{}),
			refs:    1,
			viewers: map[*viewer]struct{}{v: {}},
		}
		b.monitors[addr] = m
		b.hubMu.Unlock()

		capt, cancel, err := h.conn.SubscribeAndCapture(ctx, addr, m.feed, nil)
		if err != nil {
			m.err = err
			b.hubMu.Lock()
			if b.monitors[addr] == m {
				delete(b.monitors, addr)
			}
			b.hubMu.Unlock()
			close(m.ready)
			return nil, err
		}
		m.initFromCapture(capt, cancel)
		close(m.ready)
		return m, nil
	}
}

// evictMonitor stops and removes any active monitor for addr and notifies its
// viewers to reconnect (used when a pane transfers to another session).
func (b *Backend) evictMonitor(addr string) {
	b.hubMu.Lock()
	m := b.monitors[addr]
	if m != nil {
		delete(b.monitors, addr)
	}
	b.hubMu.Unlock()
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.broadcast(notice{kind: noticeClosed})
}

func (b *Backend) detachMonitor(m *paneMonitor, v *viewer) {
	b.hubMu.Lock()
	m.mu.Lock()
	delete(m.viewers, v)
	m.refs--
	last := m.refs <= 0
	cancel := m.cancel
	m.mu.Unlock()
	if last && b.monitors[m.addr] == m {
		delete(b.monitors, m.addr)
	}
	b.hubMu.Unlock()
	if last && cancel != nil {
		cancel()
	}
}

func (b *Backend) monitor(addr string) *paneMonitor {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	return b.monitors[addr]
}

// notifyPane tells the viewers of a pane something changed.
func (b *Backend) notifyPane(addr string, n notice) {
	if m := b.monitor(addr); m != nil {
		m.broadcast(n)
	}
}

// paneMouseMode is the mouse reporting the pane's program asked for.
func (b *Backend) paneMouseMode(addr string) termcodec.MouseMode {
	if m := b.monitor(addr); m != nil {
		return m.mouseMode()
	}
	if w := b.snapshot(); w != nil {
		if blk := w.ByAddr[addr]; blk != nil {
			p := blk.Pane
			return termcodec.MouseModeOf(p.MouseAny, p.MouseButton, p.MouseAll, p.MouseSGR)
		}
	}
	return termcodec.MouseMode{}
}

// resizeHubWindow gives the tmux window the size the control connection asks
// for, when one is open.
func (b *Backend) resizeHubWindow(ctx context.Context, sid, winID string, cols, rows int) bool {
	h := b.hubFor(sid)
	if h == nil || cols < 1 || rows < 1 || cols > 65535 || rows > 65535 {
		return false
	}
	if err := h.conn.ResizeWindow(ctx, winID, uint16(cols), uint16(rows)); err != nil {
		log.Printf("tmux resize %s: %v", winID, err)
		return false
	}
	return true
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
