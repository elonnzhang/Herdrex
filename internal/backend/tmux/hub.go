package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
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

// A chunk is output of the pane, or its new size when data is nil.
type chunk struct {
	data       []byte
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
func (v *viewer) push(data []byte) { v.send(chunk{data: bytes.Clone(data)}) }

func (v *viewer) resized(cols, rows int) { v.send(chunk{cols: cols, rows: rows}) }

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
	addr  string
	block string

	mu      sync.Mutex
	refs    int
	mouse   mouseModeTracker
	osc52   backend.OSC52Parser
	osc7501 osc7501Parser
	viewers map[*viewer]struct{}
	cancel  func()
}

func (m *paneMonitor) feed(data []byte) {
	m.mu.Lock()
	m.mouse.feed(data)
	clips := m.osc52.Feed(data)
	words := m.osc7501.feed(data)
	m.mu.Unlock()
	for _, b64 := range clips {
		m.b.emitClipboard(m.addr, m.block, b64)
	}
	for _, word := range words {
		m.b.paneStatus(m.addr, word)
	}
}

func (m *paneMonitor) reportsMouse() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mouse.enabled()
}

func (m *paneMonitor) reportsBracketedPaste() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mouse.pasteEnabled()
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
// connection if needed.
func (b *Backend) acquireHub(ctx context.Context, sid string) (*sessionHub, error) {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	if b.hubClosed {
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
			return h, nil
		}
		h.mu.Unlock()
		delete(b.hubs, sid)
	}
	octx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := b.D.OpenSessionStream(octx, sid)
	if err != nil {
		return nil, err
	}
	h := &sessionHub{b: b, sid: sid, conn: conn, refs: 1}
	b.hubs[sid] = h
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
	b.hubMu.Lock()
	m := b.monitors[addr]
	if m != nil {
		m.mu.Lock()
		m.refs++
		m.viewers[v] = struct{}{}
		m.mu.Unlock()
		b.hubMu.Unlock()
		return m, nil
	}
	m = &paneMonitor{b: b, addr: addr, block: block, refs: 1, viewers: map[*viewer]struct{}{v: {}}}
	b.monitors[addr] = m
	b.hubMu.Unlock()
	capt, cancel, err := h.conn.SubscribeAndCapture(ctx, addr, m.feed, nil)
	if err != nil {
		b.hubMu.Lock()
		if b.monitors[addr] == m {
			delete(b.monitors, addr)
		}
		b.hubMu.Unlock()
		return nil, err
	}
	m.mu.Lock()
	m.cancel = cancel
	m.mouse.seed(capt.MouseAny, capt.MouseButton, capt.MouseAll, capt.BracketPaste)
	m.mu.Unlock()
	return m, nil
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

// paneReportsMouse says whether the pane's program asked for mouse reports.
func (b *Backend) paneReportsMouse(addr string) bool {
	if m := b.monitor(addr); m != nil {
		return m.reportsMouse()
	}
	if w := b.snapshot(); w != nil {
		if blk := w.ByAddr[addr]; blk != nil {
			return blk.Pane.MouseAny
		}
	}
	return false
}

// paneBracketedPaste says whether the pane's program asked for bracketed paste.
func (b *Backend) paneBracketedPaste(ctx context.Context, addr string) bool {
	if m := b.monitor(addr); m != nil {
		return m.reportsBracketedPaste()
	}
	_ = b.Refresh(ctx)
	if w := b.snapshot(); w != nil {
		if blk := w.ByAddr[addr]; blk != nil {
			return blk.Pane.BracketPaste
		}
	}
	return false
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
