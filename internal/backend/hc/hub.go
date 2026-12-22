package hc

import (
	"bytes"
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

const (
	defaultCols    = 80
	defaultRows    = 24
	defaultCellW   = 8
	defaultCellH   = 16
	hubIdleTimeout = 30 * time.Second
)

type termSize = backend.Size

type hubNotice struct {
	theme map[string]any
	raw   []byte
}

// termHub holds one controlling (observe=false) hcctl.AttachStream per live
// terminal for instant 0-ms interactive input, PTY resize, focus, display
// facts, and mouse-mode tracking. Individual Rex data streams attach as
// independent hc observers so every viewer gets clean history + first paint
// without disturbing existing viewers.
type termHub struct {
	b         *Backend
	addr      string
	block     string
	stream    *hcctl.AttachStream
	done      chan struct{}
	primed    chan struct{}
	primeOnce sync.Once
	noticeCh  map[chan hubNotice]struct{}

	resizeMu sync.Mutex
	mu       sync.Mutex
	size     termSize
	refs     int // open Rex data streams
	mouse    termcodec.MouseModes
	osc52    termcodec.OSC52Parser
	idle     *time.Timer
	closed   bool
	lastUse  time.Time
}

func (b *Backend) ensureHub(ctx context.Context, addr, block string, withRef bool) (*termHub, chan hubNotice, error) {
	var turn chan struct{}
	for {
		b.hubMu.Lock()
		if b.hubClosed {
			b.hubMu.Unlock()
			return nil, nil, errors.New("hc: bridge closed")
		}
		if h := b.hubs[addr]; h != nil {
			h.mu.Lock()
			if !h.closed && !h.stream.ConnClosed() {
				h.lastUse = time.Now()
				var ch chan hubNotice
				if withRef {
					ch = make(chan hubNotice, 8)
					h.refs++
					h.noticeCh[ch] = struct{}{}
					if h.idle != nil {
						h.idle.Stop()
						h.idle = nil
					}
				} else if h.refs == 0 {
					h.armIdleLocked()
				}
				h.mu.Unlock()
				b.hubMu.Unlock()
				return h, ch, nil
			}
			h.mu.Unlock()
		}
		if wait := b.hubTurns[addr]; wait != nil {
			b.hubMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		turn = make(chan struct{})
		b.hubTurns[addr] = turn
		b.hubMu.Unlock()
		break
	}
	defer func() {
		b.hubMu.Lock()
		if b.hubTurns[addr] == turn {
			delete(b.hubTurns, addr)
		}
		b.hubMu.Unlock()
		close(turn)
	}()

	sz := termSize{Cols: defaultCols, Rows: defaultRows, CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
	if d, ok := b.sizeOf(block); ok {
		sz = d
	}
	cols, rows := sz.Cols, sz.Rows
	if cols == 0 {
		cols = defaultCols
	}
	if rows == 0 {
		rows = defaultRows
	}
	disp := b.displayFor(block, sz)
	st, err := b.HC.Attach(ctx, hcctl.AttachParams{
		Terminal:            addr,
		Cols:                cols,
		Rows:                rows,
		Observe:             false,
		ResizeNotifications: true,
		History:             0,
		Display:             disp,
	})
	if err != nil {
		return nil, nil, err
	}
	_ = st.Focus(true)

	h := &termHub{
		b:        b,
		addr:     addr,
		block:    block,
		stream:   st,
		done:     make(chan struct{}),
		primed:   make(chan struct{}),
		noticeCh: map[chan hubNotice]struct{}{},
		size:     sz,
		lastUse:  time.Now(),
	}
	var ch chan hubNotice
	if withRef {
		ch = make(chan hubNotice, 8)
		h.refs = 1
		h.noticeCh[ch] = struct{}{}
	} else {
		h.mu.Lock()
		h.armIdleLocked()
		h.mu.Unlock()
	}

	b.hubMu.Lock()
	if b.hubClosed {
		b.hubMu.Unlock()
		h.mu.Lock()
		h.closed = true
		if h.idle != nil {
			h.idle.Stop()
			h.idle = nil
		}
		h.mu.Unlock()
		_ = st.Close()
		return nil, nil, errors.New("hc: bridge closed")
	}
	b.hubs[addr] = h
	b.hubMu.Unlock()

	go h.drain()
	// Re-apply any resize or theme that arrived while HC.Attach was in flight.
	if d, ok := b.sizeOf(block); ok && d != sz {
		h.applySize(d)
	}
	if t := b.theme(block); t != nil {
		if latest := displayFromTheme(t, h.currentSize()); latest != nil {
			_ = st.SendFacts(map[string]any{"display": latest})
		}
	}
	return h, ch, nil
}

func (h *termHub) markPrimed() {
	h.primeOnce.Do(func() { close(h.primed) })
}

func (h *termHub) waitPrimed(ctx context.Context) {
	select {
	case <-h.primed:
		return
	default:
	}
	t := time.NewTimer(150 * time.Millisecond)
	defer t.Stop()
	select {
	case <-h.primed:
	case <-h.done:
	case <-t.C:
	case <-ctx.Done():
	}
}

func (h *termHub) drain() {
	defer func() {
		h.markPrimed()
		h.mu.Lock()
		h.closed = true
		if h.idle != nil {
			h.idle.Stop()
			h.idle = nil
		}
		h.mu.Unlock()
		_ = h.stream.Close()
		h.b.hubMu.Lock()
		if h.b.hubs[h.addr] == h {
			delete(h.b.hubs, h.addr)
		}
		h.b.hubMu.Unlock()
		close(h.done)
	}()
	for {
		ev, err := h.stream.Next(context.Background())
		if err != nil {
			return
		}
		switch ev.Kind {
		case hcctl.KindData:
			h.mu.Lock()
			h.mouse.Feed(ev.Data)
			clips := h.osc52.Feed(ev.Data)
			h.mu.Unlock()
			if len(clips) > 0 {
				if sid := h.b.sessionIDForAddr(h.addr); sid != "" {
					for _, b64 := range clips {
						h.b.ClipboardWritten(sid, h.block, b64)
					}
				}
			}
			h.markPrimed()
		case hcctl.KindResize:
			h.mu.Lock()
			changed := h.size.Cols != ev.Cols || h.size.Rows != ev.Rows
			h.size.Cols = ev.Cols
			h.size.Rows = ev.Rows
			cur := h.size
			h.mu.Unlock()
			if changed {
				h.b.mu.Lock()
				h.b.sizes[h.block] = cur
				h.b.mu.Unlock()
				if sid := h.b.sessionIDForAddr(h.addr); sid != "" {
					h.b.sizeChanged(sid, h.block, cur, h.b.Owner(h.block))
				}
			}
		case hcctl.KindClose:
			return
		}
	}
}

func (h *termHub) armIdleLocked() {
	if h.refs > 0 || h.closed {
		return
	}
	if h.idle != nil {
		h.idle.Reset(hubIdleTimeout)
		return
	}
	h.idle = time.AfterFunc(hubIdleTimeout, h.onIdle)
}

func (h *termHub) onIdle() {
	h.mu.Lock()
	if h.refs > 0 || h.closed {
		h.mu.Unlock()
		return
	}
	if rem := hubIdleTimeout - time.Since(h.lastUse); rem > 0 {
		if h.idle != nil {
			h.idle.Reset(rem)
		}
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.idle = nil
	h.mu.Unlock()

	h.b.hubMu.Lock()
	if h.b.hubs[h.addr] == h {
		delete(h.b.hubs, h.addr)
	}
	h.b.hubMu.Unlock()
	_ = h.stream.Close()
}

func (h *termHub) removeRef(ch chan hubNotice) {
	h.mu.Lock()
	delete(h.noticeCh, ch)
	if h.refs > 0 {
		h.refs--
	}
	h.lastUse = time.Now()
	if h.refs == 0 && !h.closed {
		h.armIdleLocked()
	}
	h.mu.Unlock()
}

func (h *termHub) writeInput(data []byte) error {
	h.mu.Lock()
	h.lastUse = time.Now()
	if h.refs == 0 && !h.closed {
		h.armIdleLocked()
	}
	h.mu.Unlock()
	return h.stream.WriteData(data)
}

func (h *termHub) applySize(s termSize) {
	h.resizeMu.Lock()
	defer h.resizeMu.Unlock()
	h.mu.Lock()
	if h.size == s {
		h.mu.Unlock()
		return
	}
	h.size = s
	h.lastUse = time.Now()
	h.mu.Unlock()
	if err := h.stream.Resize(s.Cols, s.Rows); err != nil {
		log.Printf("hc resize %s: %v", h.addr, err)
	}
	_ = h.stream.Focus(true)
	if disp := h.b.displayFor(h.block, s); disp != nil {
		_ = h.stream.SendFacts(map[string]any{"display": disp})
	}
}

func (h *termHub) sendTheme(theme map[string]any) {
	h.mu.Lock()
	s := h.size
	for ch := range h.noticeCh {
		select {
		case ch <- hubNotice{theme: theme}:
		default:
		}
	}
	h.mu.Unlock()
	if disp := displayFromTheme(theme, s); disp != nil {
		_ = h.stream.SendFacts(map[string]any{"display": disp})
	}
}

func (h *termHub) sendViewerBytes(raw []byte) {
	if len(raw) == 0 {
		return
	}
	cp := bytes.Clone(raw)
	h.mu.Lock()
	for ch := range h.noticeCh {
		select {
		case ch <- hubNotice{raw: cp}:
		default:
		}
	}
	h.mu.Unlock()
}

func (h *termHub) currentSize() termSize {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.size
}

func (h *termHub) mouseMode() termcodec.MouseMode {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mouse.Mode()
}

func (h *termHub) reportsBracketedPaste() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mouse.PasteEnabled()
}

func (b *Backend) hub(addr string) *termHub {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	return b.hubs[addr]
}

func (b *Backend) closeAllHubs() {
	b.hubMu.Lock()
	b.hubClosed = true
	hubs := make([]*termHub, 0, len(b.hubs))
	for _, h := range b.hubs {
		hubs = append(hubs, h)
	}
	b.hubs = map[string]*termHub{}
	b.hubMu.Unlock()
	for _, h := range hubs {
		h.mu.Lock()
		h.closed = true
		if h.idle != nil {
			h.idle.Stop()
			h.idle = nil
		}
		h.mu.Unlock()
		_ = h.stream.Close()
	}
}

func (b *Backend) displayFor(block string, sz termSize) *hcctl.Display {
	return displayFromTheme(b.theme(block), sz)
}

func displayFromTheme(theme map[string]any, sz termSize) *hcctl.Display {
	d := &hcctl.Display{}
	has := false
	if theme != nil {
		if fg, _ := theme["foreground"].(string); fg != "" {
			d.FG = fg
			has = true
		}
		if bg, _ := theme["background"].(string); bg != "" {
			d.BG = bg
			has = true
		}
		if cur, _ := theme["cursor"].(string); cur != "" {
			d.Cursor = cur
			has = true
		}
	}
	if sz.CellWidthPx > 0 && sz.CellHeightPx > 0 {
		cell := [2]uint32{sz.CellWidthPx, sz.CellHeightPx}
		d.Cell = &cell
		has = true
	}
	if !has {
		return nil
	}
	return d
}
