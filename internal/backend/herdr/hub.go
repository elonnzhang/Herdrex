package herdr

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/herdr"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// A hub holds the one direct terminal connection to a Herdr pane and fans
// its frames out to every Rex data stream of that pane.

const (
	hubQueue      = 256 // frames buffered per stream before it is dropped
	closeBlock    = websocket.StatusCode(4000)
	closeReconnct = websocket.StatusCode(1013)
)

var traceFrames = os.Getenv("HERDREX_TRACE") != ""

type streamMsg struct {
	frame  *term.Frame
	theme  map[string]any       // set_theme arguments to send as a theme APC
	mouse  bool                 // the program turned mouse reports on or off
	code   websocket.StatusCode // set on the last message
	why    string
	exited bool // the program exited: send child_exited before closing
	// history goes into the client's scrollback before frame, a full one
	history *historyPush
}

type sub struct {
	out      chan streamMsg
	waitFull bool
	history  *historyPush // rows to send before the next full frame
}

type hub struct {
	b       *Backend
	pane    string
	conn    *term.Conn
	control bool // false: observing because another client controls the pane
	done    chan struct{}

	kick   chan struct{} // a stream wants history read (history.go)
	active chan struct{} // a frame came

	mu    sync.Mutex
	subs  map[*sub]struct{}
	size  term.Size
	mouse bool // the program asked for mouse reports (known only when controlling)
	hist  historyState
}

func (b *Backend) protocol(ctx context.Context) (uint32, error) {
	b.mu.Lock()
	p := b.proto
	b.mu.Unlock()
	if p != 0 {
		return p, nil
	}
	var r struct {
		Protocol uint32 `json:"protocol"`
	}
	if err := b.H.Call(ctx, "ping", nil, &r); err != nil {
		return 0, err
	}
	b.mu.Lock()
	b.proto = r.Protocol
	b.mu.Unlock()
	return r.Protocol, nil
}

// join adds a stream to the pane's hub, starting the hub if needed. Only
// one start or stop of a pane's hub runs at a time, outside hubMu, so a slow
// terminal holds up only its own pane.
func (b *Backend) join(ctx context.Context, pane, block string) (*hub, *sub, error) {
	for {
		b.hubMu.Lock()
		if h := b.hubs[pane]; h != nil {
			s := &sub{out: make(chan streamMsg, hubQueue), waitFull: true}
			h.mu.Lock()
			h.subs[s] = struct{}{}
			size := h.size
			if len(h.hist.tail) > 0 {
				s.history = &historyPush{rows: slices.Clone(h.hist.tail)}
			}
			read := h.hist.cols != 0
			h.mu.Unlock()
			b.hubMu.Unlock()
			if !read {
				h.kickHistory()
			}
			h.conn.Resize(size) // Herdr answers with a full frame for the newcomer
			return h, s, nil
		}
		if busy := b.turns[pane]; busy != nil {
			b.hubMu.Unlock()
			select {
			case <-busy:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		done := b.takeTurn(pane)
		b.hubMu.Unlock()
		h, first, err := b.startHub(ctx, pane, block)
		b.hubMu.Lock()
		defer b.hubMu.Unlock()
		defer done()
		if err != nil {
			return nil, nil, err
		}
		b.hubs[pane] = h
		s := &sub{out: make(chan streamMsg, hubQueue)}
		h.subs[s] = struct{}{}
		s.out <- streamMsg{frame: first}
		go h.run()
		go h.keepHistory()
		h.kickHistory()
		return h, s, nil
	}
}

// takeTurn marks a start or stop of the pane's hub as running, until the
// returned func, called with hubMu held, ends it.
func (b *Backend) takeTurn(pane string) func() {
	t := make(chan struct{})
	b.turns[pane] = t
	return func() {
		delete(b.turns, pane)
		close(t)
	}
}

func (b *Backend) startHub(ctx context.Context, pane, block string) (*hub, *term.Frame, error) {
	proto, err := b.protocol(ctx)
	if err != nil {
		return nil, nil, err
	}
	layout := b.layoutSize(ctx, pane)
	size := layout
	if d, ok := b.appliedSize(block); ok {
		size = d
	}
	sock := herdr.LocalClientSocket(b.H.Socket)
	for _, control := range []bool{true, false} {
		if !control { // Herdr renders an observer's frames at the size it sends
			size = layout
		}
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		c, err := term.Dial(dctx, sock, proto, size)
		cancel()
		if err != nil {
			return nil, nil, err
		}
		if control {
			err = c.Control(pane, false)
		} else {
			err = c.Observe(pane)
		}
		var f *term.Frame
		var mouse bool
		if err == nil {
			f, mouse, err = firstFrame(ctx, c)
		}
		if err == nil {
			log.Printf("terminal %s: attached (control=%v) %dx%d", pane, control, f.Width, f.Height)
			if !control {
				size.Cols, size.Rows = f.Width, f.Height
			}
			return &hub{
				b: b, pane: pane, conn: c, control: control, done: make(chan struct{}),
				kick: make(chan struct{}, 1), active: make(chan struct{}, 1),
				subs: map[*sub]struct{}{}, size: size, mouse: mouse,
			}, f, nil
		}
		c.Close()
		if !control || !strings.Contains(err.Error(), "already has an attached client") {
			return nil, nil, err
		}
		log.Printf("terminal %s: controlled elsewhere, observing", pane)
	}
	panic("unreachable")
}

// firstFrameTimeout bounds the wait for the first frame. Herdr holds back a
// terminal's frames while its program has synchronized output (mode 2026) on
// (src/server/headless/render.rs:774), so a program that never turns it off
// would otherwise keep the pane's streams waiting.
var firstFrameTimeout = 5 * time.Second

// firstFrame waits for the first frame, noting the mouse capture state
// Herdr may send before it. It closes c and fails when ctx ends or no frame
// comes within firstFrameTimeout.
func firstFrame(ctx context.Context, c *term.Conn) (*term.Frame, bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, firstFrameTimeout,
		fmt.Errorf("no frame within %v", firstFrameTimeout))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	mouse := false
	for {
		m, err := c.Next()
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, context.Cause(ctx)
			}
			return nil, false, err
		}
		switch m := m.(type) {
		case *term.Frame:
			if !stop() { // ctx ended as the frame arrived and c is closed
				return nil, false, context.Cause(ctx)
			}
			return m, mouse, nil
		case *term.MouseCapture:
			mouse = m.Enabled
		case *term.Shutdown:
			return nil, false, errors.New(m.Reason)
		}
	}
}

// run forwards frames until Herdr ends the attachment.
func (h *hub) run() {
	reason := "connection lost"
	for {
		m, err := h.conn.Next()
		if err != nil {
			break
		}
		if s, ok := m.(*term.Shutdown); ok {
			reason = s.Reason
			break
		}
		// Herdr 0.9.5 sends bells and clipboard writes only to its foreground
		// shell client, which a terminal attachment never is, so these do not
		// arrive yet. They are forwarded for a Herdr that sends them.
		if _, ok := m.(*term.Bell); ok {
			h.b.paneBell(h.pane)
			continue
		}
		if c, ok := m.(*term.Clipboard); ok {
			h.b.paneClipboard(h.pane, c.Data)
			continue
		}
		if mc, ok := m.(*term.MouseCapture); ok {
			h.mu.Lock()
			h.mouse = mc.Enabled
			for s := range h.subs { // a dropped notice is caught up at the next frame
				select {
				case s.out <- streamMsg{mouse: true}:
				default:
				}
			}
			h.mu.Unlock()
			continue
		}
		f, ok := m.(*term.Frame)
		if !ok {
			continue
		}
		select {
		case h.active <- struct{}{}:
		default:
		}
		h.mu.Lock()
		if traceFrames {
			log.Printf("terminal %s: frame seq=%d %dx%d full=%v %dB subs=%d", h.pane, f.Seq, f.Width, f.Height, f.Full, len(f.Bytes), len(h.subs))
		}
		for s := range h.subs {
			if s.waitFull && !f.Full {
				continue
			}
			s.waitFull = false
			msg := streamMsg{frame: f}
			if f.Full {
				msg.history, s.history = s.history, nil
			}
			select {
			case s.out <- msg:
			default: // too slow: a closed channel makes it reconnect
				delete(h.subs, s)
				close(s.out)
			}
		}
		h.mu.Unlock()
	}
	h.conn.Close()
	close(h.done)
	h.b.hubMu.Lock()
	if h.b.hubs[h.pane] == h {
		delete(h.b.hubs, h.pane)
	}
	h.b.hubMu.Unlock()
	code, why, exited := closeReconnct, "data reconnect required", false
	if reason == "detached" {
		return
	}
	// Herdr says "terminal <id> exited" only once the pane is gone. Other
	// endings need a look at the pane.
	gone := strings.HasPrefix(reason, "terminal ") && strings.HasSuffix(reason, " exited")
	if !gone {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := h.b.pane(ctx, h.pane)
		cancel()
		gone = err != nil && isPaneGone(err)
	}
	if gone {
		code, why, exited = closeBlock, "block closed", true
	}
	log.Printf("terminal %s: ended (%s)", h.pane, reason)
	h.mu.Lock()
	for s := range h.subs {
		delete(h.subs, s)
		select {
		case s.out <- streamMsg{code: code, why: why, exited: exited}:
		default:
		}
		close(s.out)
	}
	h.mu.Unlock()
}

// leave removes a stream. The last one restores the layout size, which
// Herdr does not do on detach, and detaches.
func (b *Backend) leave(h *hub, s *sub) {
	b.hubMu.Lock()
	h.mu.Lock()
	delete(h.subs, s)
	n := len(h.subs)
	h.mu.Unlock()
	if n > 0 || b.hubs[h.pane] != h {
		b.hubMu.Unlock()
		return
	}
	delete(b.hubs, h.pane)
	done := b.takeTurn(h.pane) // a new Control must not race the old attachment
	b.hubMu.Unlock()
	defer func() {
		b.hubMu.Lock()
		done()
		b.hubMu.Unlock()
	}()
	if h.control {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		size := b.layoutSize(ctx, h.pane)
		cancel()
		h.conn.Resize(size)
	}
	h.conn.Detach()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		h.conn.Close()
	}
	log.Printf("terminal %s: detached", h.pane)
}

// apply resizes the PTY of a controlling hub.
func (h *hub) apply(s term.Size) {
	h.mu.Lock()
	if h.size == s {
		h.mu.Unlock()
		return
	}
	h.size = s
	h.mu.Unlock()
	h.conn.Resize(s)
}

// repaint has Herdr send every stream a full frame: Herdr answers each
// Resize with one, even when the size is unchanged.
func (h *hub) repaint() { h.conn.Resize(h.current()) }

// sendTheme queues a theme change for every stream of the hub.
func (h *hub) sendTheme(t map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.out <- streamMsg{theme: t}:
		default:
		}
	}
}

// A plain shell leaves the mouse to the client, which selects and scrolls
// the history the hub copies into it (history.go). While the program reports
// the mouse, streams ask for any-motion SGR reports; Herdr drops the events
// the program's own mode does not ask for (1000 gets no motion, 1002 only
// drags).
const (
	shellMouseMode = "\x1b[?1002l\x1b[?1003l\x1b[?1006l"
	tuiMouseMode   = "\x1b[?1002l\x1b[?1003h\x1b[?1006h"
)

// bracketedPaste stays on in the client, as Herdr's own attach client keeps
// it: the client marks every paste, and Herdr marks it again for the program
// only if the program asked for bracketed paste (see pasteInput).
var bracketedPaste = []byte("\x1b[?2004h")

// noAutowrap turns autowrap off in the client, as Herdr's own attach client
// does (src/client/terminal_setup.rs, DisableLineWrap). Herdr's frames place
// every row themselves. With autowrap on, a Ghostty emulator such as
// Rex.app's reflows its rows when its grid changes (Terminal.zig resize
// reflows only then), and Herdr's next frames repaint only the cells Herdr
// changed, so the reflowed history stays scrambled.
var noAutowrap = []byte("\x1b[?7l")

// reportsMouse says whether mouse events go to the program.
func (h *hub) reportsMouse() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mouse
}

func (h *hub) current() term.Size {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.size
}

// ended reports whether the hub's connection has finished.
func (h *hub) ended() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

func (b *Backend) hub(pane string) *hub {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	return b.hubs[pane]
}

// isPaneGone reports a not-found error, from Herdr or as b.call rewrote it.
func isPaneGone(err error) bool {
	var he *jsonapi.Error
	var re *rex.Error
	return errors.As(err, &he) && strings.HasSuffix(he.Code, "not_found") ||
		errors.As(err, &re) && re.Code == "not_found"
}
