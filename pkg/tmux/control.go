package tmux

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errStreamClosed = errors.New("tmux: control connection closed")
	// errNotSent is a command that never reached tmux, so it can run another
	// way without running twice.
	errNotSent = fmt.Errorf("%w before the command was sent", errStreamClosed)
)

// IsNotSent says whether err is a control client's that ended before any
// of the input or command reached tmux, so that sending it another way does
// not send it twice.
func IsNotSent(err error) bool { return errors.Is(err, errNotSent) }

// partlySent is the error of input of which a part reached tmux: sending it
// again would repeat that part.
func partlySent(err error, sent int) error {
	if errors.Is(err, errNotSent) {
		return fmt.Errorf("%w after %d bytes", errStreamClosed, sent)
	}
	return err
}

// unescapeCapture decodes the lines of capture-pane -C: \ooo and \\.
func unescapeCapture(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			if s[i+1] == '\\' {
				out = append(out, '\\')
				i++
				continue
			}
			if i+3 < len(s) && isOct(s[i+1]) && isOct(s[i+2]) && isOct(s[i+3]) {
				out = append(out, (s[i+1]-'0')*64+(s[i+2]-'0')*8+(s[i+3]-'0'))
				i += 3
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// tq quotes s as one tmux command word that tmux does not expand.
func tq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

type cmdResult struct {
	lines []string
	err   error
}

type cmdEntry struct {
	ch    chan cmdResult
	after func() // runs in the reader goroutine, once the result is delivered
	rest  int    // the entries after it in its command list, which tmux drops when it fails
}

type subscriber struct {
	onOutput func([]byte)
	onResize func(cols, rows int)
	active   atomic.Bool
}

type sessionStream struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	done   chan struct{}
	target Target
	stderr *boundedBuffer

	// ready is closed once tmux answered the attach-session that started
	// the client; startErr, then set, is why the attach failed.
	ready     chan struct{}
	readyOnce sync.Once
	startErr  error
	sawExit   atomic.Bool
	closing   atomic.Bool

	noRawPaste   atomic.Bool // tmux knows no paste-buffer -S, and pastes control characters as they are
	noWindowSize atomic.Bool // tmux 3.2 knows only refresh-client -C WxH, not @window:WxH

	writeMu sync.Mutex // one line written to stdin at a time, in the order of pending

	mu        sync.Mutex
	sessionID string
	pending   []*cmdEntry
	subs      map[string][]*subscriber
	closed    bool
	// exitErr is why the client ended when neither tmux, with %exit, nor
	// Close ended it.
	exitErr error

	events func(line string) // notification lines outside blocks
}

func (s *sessionStream) setExitErr(err error) {
	s.mu.Lock()
	if s.exitErr == nil {
		s.exitErr = err
	}
	s.mu.Unlock()
}

func (s *sessionStream) endErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitErr
}

// boundedBuffer keeps the first bytes written to it, for an error message.
type boundedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const stderrKeep = 4 << 10

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := stderrKeep - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

func (s *sessionStream) currentSession() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// openStream attaches a control mode client to the session, and returns
// once tmux has answered the attach: an error such as "can't find session"
// when it failed.
func openStream(ctx context.Context, t Target, sessionID, flags string, events func(string)) (*sessionStream, error) {
	cmd := t.command(nil, "-C", "attach-session", "-t", sessionID, "-f", flags)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &boundedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &sessionStream{
		cmd:       cmd,
		stdin:     stdin,
		done:      make(chan struct{}),
		target:    t,
		stderr:    stderr,
		ready:     make(chan struct{}),
		sessionID: sessionID,
		subs:      map[string][]*subscriber{},
		events:    events,
	}
	go s.readLoop(bufio.NewReaderSize(stdout, 256<<10))
	select {
	case <-s.ready:
	case <-ctx.Done():
		s.Close()
		return nil, ctx.Err()
	}
	if s.startErr != nil {
		s.Close()
		return nil, s.startErr
	}
	return s, nil
}

// markReady records how the attach went, once.
func (s *sessionStream) markReady(err error) {
	s.readyOnce.Do(func() {
		s.startErr = err
		close(s.ready)
	})
}

func (s *sessionStream) Done() <-chan struct{} { return s.done }

func (s *sessionStream) readLoop(r *bufio.Reader) {
	defer func() {
		msg := s.stderr.String()
		if msg == "" {
			msg = "tmux: control attach failed"
		}
		s.markReady(errors.New(msg))
		if !s.sawExit.Load() && !s.closing.Load() {
			s.setExitErr(fmt.Errorf("tmux: control connection ended without %%exit: %s", cmp.Or(s.stderr.String(), "EOF")))
		}
		s.finish()
	}()
	var (
		inBlock bool
		endH    string
		errH    string
		isCmd   bool
		isStart bool // the block that answers the attach-session
		started bool
		lines   []string
	)
	for {
		b, err := r.ReadBytes('\n')
		if len(b) > 0 || err == nil {
			line := strings.TrimSuffix(string(b), "\n")
			line = strings.TrimSuffix(line, "\r")
			switch {
			case inBlock:
				switch {
				case line == endH || line == errH:
					inBlock = false
					switch {
					case isCmd:
						s.deliver(lines, line == errH)
					case isStart && line == errH:
						msg := strings.TrimSpace(strings.Join(lines, "\n"))
						s.markReady(errors.New(cmp.Or(msg, s.stderr.String(), "tmux: control attach failed")))
					case isStart:
						s.markReady(nil)
					}
					isStart = false
					lines = nil
				default:
					lines = append(lines, line)
				}
			case strings.HasPrefix(line, "%begin "):
				args := strings.TrimPrefix(line, "%begin ")
				inBlock, endH, errH = true, "%end "+args, "%error "+args
				isCmd = strings.HasSuffix(args, " 1")
				isStart = !isCmd && !started
				started = true
				lines = nil
			case strings.HasPrefix(line, "%exit"):
				s.sawExit.Store(true)
				return
			default:
				if strings.HasPrefix(line, "%") {
					// A notification means the client is attached, should a
					// tmux not answer the attach with a block of its own.
					started = true
					s.markReady(nil)
				}
				if id, data, ok := ParseOutputNotification(line); ok {
					s.dispatch(id, data)
					break
				}
				if id, ok := strings.CutPrefix(line, "%pause "); ok {
					if id = strings.TrimSpace(id); id != "" {
						go func(pane string) {
							cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							_, _ = s.exec(cctx, "refresh-client -A "+tq(pane)+":continue")
						}(id)
					}
					break
				}
				if strings.HasPrefix(line, "%client-session-changed ") {
					if f := strings.Fields(line); len(f) >= 3 && strings.HasPrefix(f[2], "$") {
						s.mu.Lock()
						s.sessionID = f[2]
						s.mu.Unlock()
					}
				}
				if strings.HasPrefix(line, "%layout-change ") {
					s.layoutChanged(line)
				}
				if s.events != nil && strings.HasPrefix(line, "%") {
					s.events(line)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *sessionStream) dispatch(pane string, data []byte) {
	s.mu.Lock()
	subs := s.subs[pane]
	s.mu.Unlock()
	for _, sub := range subs {
		if sub.active.Load() {
			sub.onOutput(data)
		}
	}
}

// layoutChanged gives the subscribers of the window's panes their sizes.
// tmux sends "%layout-change @1 LAYOUT VISIBLE FLAGS" before any output the
// panes write at their new sizes. A zoomed pane has its size in the visible
// layout; the others keep theirs in the layout.
func (s *sessionStream) layoutChanged(line string) {
	f := strings.Fields(line)
	if len(f) < 4 {
		return
	}
	sizes := PaneSizes(f[2])
	for id, wh := range PaneSizes(f[3]) {
		sizes[id] = wh
	}
	s.mu.Lock()
	var calls []func()
	for id, wh := range sizes {
		for _, sub := range s.subs[id] {
			if sub.onResize != nil {
				calls = append(calls, func() {
					if sub.active.Load() {
						sub.onResize(wh[0], wh[1])
					}
				})
			}
		}
	}
	s.mu.Unlock()
	for _, call := range calls {
		call()
	}
}

func (s *sessionStream) deliver(lines []string, failed bool) {
	s.mu.Lock()
	var e *cmdEntry
	var dropped []*cmdEntry
	if len(s.pending) > 0 {
		e, s.pending = s.pending[0], s.pending[1:]
		if failed {
			n := min(e.rest, len(s.pending))
			dropped, s.pending = s.pending[:n], s.pending[n:]
		}
	}
	s.mu.Unlock()
	if e == nil {
		return
	}
	res := cmdResult{lines: lines}
	if failed {
		res.err = errors.New(strings.TrimSpace(strings.Join(lines, "\n")))
		if res.err.Error() == "" {
			res.err = errors.New("tmux command failed")
		}
	}
	e.ch <- res
	for _, d := range dropped {
		d.ch <- cmdResult{err: fmt.Errorf("not run: %w", res.err)}
	}
	if e.after != nil {
		e.after()
	}
}

func (s *sessionStream) finish() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, e := range pending {
		e.ch <- cmdResult{err: errStreamClosed}
	}
	s.stdin.Close()
	go func() {
		t := time.AfterFunc(2*time.Second, func() { s.cmd.Process.Kill() })
		s.cmd.Wait()
		t.Stop()
	}()
	close(s.done)
}

// send writes one line of one or more commands and queues their results.
// The results are queued before the line is written, so the reader finds
// them however fast tmux answers; s.mu is not held while the write blocks,
// so the reader and finish never wait on a full pipe.
func (s *sessionStream) send(line string, entries []*cmdEntry) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errNotSent
	}
	s.pending = append(s.pending, entries...)
	s.mu.Unlock()
	n, err := io.WriteString(s.stdin, line+"\n")
	if err == nil {
		return nil
	}
	if n > 0 {
		// tmux got part of the line: what it reads next no longer lines up
		// with pending.
		s.setExitErr(fmt.Errorf("tmux: control write failed part way: %w", err))
		s.finish()
		return errStreamClosed
	}
	s.mu.Lock()
	if !s.closed { // else finish already answered entries
		s.pending = slices.DeleteFunc(s.pending, func(e *cmdEntry) bool { return slices.Contains(entries, e) })
	}
	s.mu.Unlock()
	return errNotSent
}

// batch runs commands together, with nothing between them, and returns each
// result. after, if set, runs in the reader goroutine once the last result
// came.
func (s *sessionStream) batch(ctx context.Context, cmds []string, after func()) ([]cmdResult, error) {
	entries := make([]*cmdEntry, len(cmds))
	for i := range cmds {
		entries[i] = &cmdEntry{ch: make(chan cmdResult, 1), rest: len(cmds) - 1 - i}
	}
	entries[len(entries)-1].after = after
	if err := s.send(strings.Join(cmds, " ; "), entries); err != nil {
		return nil, err
	}
	out := make([]cmdResult, len(entries))
	for i, e := range entries {
		select {
		case out[i] = <-e.ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.done:
			select {
			case out[i] = <-e.ch:
			default:
				return nil, errStreamClosed
			}
		}
	}
	return out, nil
}

// exec runs one command.
func (s *sessionStream) exec(ctx context.Context, cmd string) ([]string, error) {
	res, err := s.batch(ctx, []string{cmd}, nil)
	if err != nil {
		return nil, err
	}
	return res[0].lines, res[0].err
}

const captureHistoryLines = 1000

// SubscribeAndCapture implements SessionStreamConn.
func (s *sessionStream) SubscribeAndCapture(ctx context.Context, paneID string, onOutput func([]byte), onResize func(cols, rows int)) (PaneCapture, func(), error) {
	sub := &subscriber{onOutput: onOutput, onResize: onResize}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return PaneCapture{}, nil, errStreamClosed
	}
	s.subs[paneID] = append(s.subs[paneID], sub)
	s.mu.Unlock()
	cancel := func() {
		sub.active.Store(false)
		s.mu.Lock()
		list := s.subs[paneID]
		for i, x := range list {
			if x == sub {
				s.subs[paneID] = append(list[:i:i], list[i+1:]...)
				break
			}
		}
		if len(s.subs[paneID]) == 0 {
			delete(s.subs, paneID)
		}
		s.mu.Unlock()
	}
	const sep = "\t"
	info := strings.Join([]string{
		"#{pane_width}", "#{pane_height}", "#{cursor_x}", "#{cursor_y}", "#{cursor_flag}",
		"#{alternate_on}", "#{alternate_saved_x}", "#{alternate_saved_y}",
		"#{bracket_paste_flag}", "#{mouse_any_flag}", "#{mouse_sgr_flag}", "#{mouse_button_flag}", "#{mouse_all_flag}",
		"#{history_size}",
	}, sep)
	// The screens go into tmux buffers, in the same command list as the
	// subscription starts, and are read with a tmux process of their own:
	// pane text in a control mode answer could hold a line that ends it.
	t := tq(paneID)
	tag := fmt.Sprintf("herdrex-cap-%s-%d", pasteTag, pastes.Add(1))
	screenBuf, histBuf, altBuf := tag+"-s", tag+"-h", tag+"-a"
	res, err := s.batch(ctx, []string{
		"display-message -p -t " + t + " " + tq(info),
		// Capture the visible screen on its own so its first row starts from
		// default SGR rather than inheriting attributes from history lines.
		"capture-pane -b " + tq(screenBuf) + " -e -C -t " + t,
		"capture-pane -q -b " + tq(histBuf) + " -e -C -t " + t + " -S -" + strconv.Itoa(captureHistoryLines) + " -E -1",
		"capture-pane -a -q -b " + tq(altBuf) + " -e -C -t " + t,
	}, func() { sub.active.Store(true) })
	cleanup := func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer ccancel()
		for _, b := range []string{screenBuf, histBuf, altBuf} { // one at a time: a missing one fails
			_, _ = s.exec(cctx, "delete-buffer -b "+tq(b))
		}
	}
	fail := func(err error) (PaneCapture, func(), error) {
		cancel()
		go cleanup()
		return PaneCapture{}, nil, err
	}
	if err != nil {
		return fail(err)
	}
	if res[0].err != nil {
		return fail(res[0].err)
	}
	if res[1].err != nil {
		return fail(res[1].err)
	}
	if len(res[0].lines) == 0 {
		return fail(fmt.Errorf("tmux: no pane info for %s", paneID))
	}
	f := strings.Split(res[0].lines[0], sep)
	if len(f) < 14 {
		return fail(fmt.Errorf("tmux: pane info for %s has %d fields", paneID, len(f)))
	}
	atoi := func(i int) int { n, _ := strconv.Atoi(f[i]); return n }
	flag := func(i int) bool { return f[i] != "" && f[i] != "0" }
	alternate := flag(5)
	histWant := min(atoi(13), captureHistoryLines)
	screenLines, err := s.readBuffer(ctx, screenBuf)
	if err != nil {
		return fail(err)
	}
	var histLines []string
	if !alternate && histWant > 0 {
		if histLines, err = s.readBuffer(ctx, histBuf); err != nil {
			return fail(err)
		}
	}
	var altLines []string
	if alternate {
		if altLines, err = s.readBuffer(ctx, altBuf); err != nil {
			return fail(err)
		}
	}
	cleanup()
	width, height := atoi(0), atoi(1)
	savedX, savedY := atoi(6), atoi(7)
	if !alternate || savedX < 0 || savedX >= max(width, 1) {
		savedX = 0
	}
	if !alternate || savedY < 0 || savedY >= max(height, 1) {
		savedY = 0
	}
	c := PaneCapture{
		Width: width, Height: height, CursorX: atoi(2), CursorY: atoi(3), CursorVisible: flag(4),
		AlternateOn: alternate, SavedCursorX: savedX, SavedCursorY: savedY,
		BracketPaste: flag(8), MouseAny: flag(9), MouseSGR: flag(10), MouseButton: flag(11), MouseAll: flag(12),
	}
	rows := func(lines []string, n int) [][]byte {
		out := make([][]byte, 0, n)
		for i := range n {
			if i < len(lines) {
				out = append(out, unescapeCapture(lines[i]))
			} else {
				out = append(out, nil)
			}
		}
		return out
	}
	if c.AlternateOn {
		c.NormalVisible = rows(altLines, c.Height)
		c.AltVisible = rows(screenLines, c.Height)
	} else {
		c.NormalVisible = rows(screenLines, c.Height)
		if histWant > 0 {
			h := histLines
			if len(h) > histWant {
				h = h[len(h)-histWant:]
			}
			for _, l := range h {
				c.History = append(c.History, unescapeCapture(l))
			}
		}
	}
	return c, cancel, nil
}

// readBuffer reads a tmux buffer with a tmux process, not through the
// control client, and returns its lines. One show-buffer a process: tmux
// closes the client's output after the first.
func (s *sessionStream) readBuffer(ctx context.Context, name string) ([]string, error) {
	cmd := s.target.command(ctx, "show-buffer", "-b", name)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("tmux show-buffer: %s", cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	out := strings.TrimSuffix(stdout.String(), "\n")
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// pasteFrom is the size from which input goes into a pane through a tmux
// buffer rather than key by key: tmux takes ~30 ms to type 4 KiB, and ~3 ms
// to paste it. Like tmux's own paste, it goes to the program even when the
// pane is in a mode such as copy mode, which typed keys would drive.
const pasteFrom = 256

var (
	pastes   atomic.Uint64
	pasteTag = func() string {
		var b [4]byte
		if _, err := rand.Read(b[:]); err == nil {
			return hex.EncodeToString(b[:])
		}
		return strconv.Itoa(os.Getpid())
	}()
)

func isUnknownPasteSFlag(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unknown flag -S") || strings.Contains(msg, "usage: paste-buffer")
}

// SendBytes types data into the pane, or pastes it when it is long.
func (s *sessionStream) SendBytes(ctx context.Context, paneID string, data []byte) error {
	if len(data) >= pasteFrom && bytes.IndexByte(data, 0) < 0 { // a tmux string holds no NUL
		return s.paste(ctx, paneID, data, false)
	}
	return sendBytes(ctx, paneID, data, func(ctx context.Context, cmd string) error {
		_, err := s.exec(ctx, cmd)
		return err
	})
}

// Paste pastes data into the pane using paste-buffer -p so tmux itself wraps
// the payload in bracketed-paste markers iff the pane's program enabled
// bracketed paste mode.
func (s *sessionStream) Paste(ctx context.Context, paneID string, data []byte) error {
	data = bytes.ReplaceAll(data, []byte{0}, nil)
	if len(data) == 0 {
		return nil
	}
	return s.paste(ctx, paneID, data, true)
}

func (s *sessionStream) paste(ctx context.Context, paneID string, data []byte, bracketed bool) error {
	const chunk = 32 << 10
	sent := 0
	for len(data) > 0 {
		n := min(len(data), chunk)
		buf := tq(fmt.Sprintf("herdrex-%s-%d", pasteTag, pastes.Add(1)))
		useS := !s.noRawPaste.Load()
		flags := "-d"
		if bracketed {
			flags += "p"
		}
		if useS {
			flags += "S" // -S keeps control characters, which tmux 3.6 and later replace
		}
		res, err := s.batch(ctx, []string{
			"set-buffer -b " + buf + " -- " + dq(data[:n]),
			"paste-buffer " + flags + " -r -b " + buf + " -t " + tq(paneID),
		}, nil)
		if err != nil {
			go func(name string) {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _ = s.exec(cctx, "delete-buffer -b "+name)
			}(buf)
			if sent > 0 {
				return partlySent(err, sent)
			}
			return err
		}
		if res[0].err != nil {
			if useS && isUnknownPasteSFlag(res[0].err) {
				s.noRawPaste.Store(true)
				continue
			}
			return res[0].err
		}
		if res[1].err != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = s.exec(cctx, "delete-buffer -b "+buf)
			cancel()
			if useS && isUnknownPasteSFlag(res[1].err) {
				s.noRawPaste.Store(true)
				continue
			}
			return res[1].err
		}
		data = data[n:]
		sent += n
	}
	return nil
}

// dq quotes b for a tmux command in double quotes, which, unlike tq's single
// quotes, can hold any byte but NUL.
func dq(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b) + len(b)/4 + 2)
	sb.WriteByte('"')
	for _, c := range b {
		// tmux expands a ~ that starts a word, even in double quotes.
		if c >= ' ' && c < 0x7f && c != '"' && c != '\\' && c != '$' && c != '~' {
			sb.WriteByte(c)
			continue
		}
		sb.Write([]byte{'\\', '0' + c>>6, '0' + c>>3&7, '0' + c&7})
	}
	sb.WriteByte('"')
	return sb.String()
}

// ResizeWindow sets the size this client gives the window. tmux 3.2 knows
// only refresh-client -C WxH, not @window:WxH, and falls back to resize-window.
func (s *sessionStream) ResizeWindow(ctx context.Context, windowID string, cols, rows uint16) error {
	if !s.noWindowSize.Load() {
		_, err := s.exec(ctx, fmt.Sprintf("refresh-client -C %s", tq(fmt.Sprintf("%s:%dx%d", windowID, cols, rows))))
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "bad size argument") {
			return err
		}
		s.noWindowSize.Store(true)
	}
	_, err := s.exec(ctx, fmt.Sprintf("resize-window -t %s -x %d -y %d", tq(windowID), cols, rows))
	return err
}

func (s *sessionStream) Close() error {
	s.closing.Store(true)
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if !closed {
		s.stdin.Close()
		select {
		case <-s.done:
		case <-time.After(time.Second):
			s.cmd.Process.Kill()
			<-s.done
		}
	}
	return nil
}

// sendBytes types data with send-keys -H, in chunks, through run. An error
// after the first chunk is never errNotSent: that chunk was typed.
func sendBytes(ctx context.Context, paneID string, data []byte, run func(context.Context, string) error) error {
	const chunk = 1024
	sent := 0
	for len(data) > 0 {
		n := min(len(data), chunk)
		var b strings.Builder
		b.WriteString("send-keys -H -t ")
		b.WriteString(tq(paneID))
		for _, c := range data[:n] {
			fmt.Fprintf(&b, " %02x", c)
		}
		if err := run(ctx, b.String()); err != nil {
			if sent > 0 {
				return partlySent(err, sent)
			}
			return err
		}
		data = data[n:]
		sent += n
	}
	return nil
}

func isTopologyNotification(line string) bool {
	name, _, _ := strings.Cut(line, " ")
	switch {
	case name == "%sessions-changed", name == "%layout-change", name == "%pane-mode-changed",
		strings.HasPrefix(name, "%session-"), strings.HasPrefix(name, "%window-"), strings.HasPrefix(name, "%unlinked-window-"),
		name == "%client-session-changed":
		return true
	}
	return false
}

// WatchTopology calls onEvent whenever sessions, windows or layouts change,
// until the server goes away or ctx ends. It fails at once when the server
// has no session to attach to. While it runs, the driver's commands go
// through its control client rather than a tmux process each.
func (d *CLIDriver) WatchTopology(ctx context.Context, sessionID string, onEvent func()) error {
	s, err := openStream(ctx, d.Target, sessionID, "ignore-size,no-detach-on-destroy,no-output", func(line string) {
		if isTopologyNotification(line) {
			onEvent()
		}
	})
	if err != nil {
		return err
	}
	d.ctl.Store(s)
	d.onTopology.Store(&onEvent)
	defer func() {
		d.onTopology.CompareAndSwap(&onEvent, nil)
		d.ctl.CompareAndSwap(s, nil)
		s.Close()
	}()
	select {
	case <-s.done:
		return s.endErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OpenSessionStream attaches a control mode client to a session.
func (d *CLIDriver) OpenSessionStream(ctx context.Context, sessionID string) (SessionStreamConn, error) {
	return openStream(ctx, d.Target, sessionID, "ignore-size,no-detach-on-destroy", func(line string) {
		if isTopologyNotification(line) {
			if fn := d.onTopology.Load(); fn != nil && *fn != nil {
				(*fn)()
			}
		}
	})
}
