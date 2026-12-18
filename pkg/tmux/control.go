package tmux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}

	noRawPaste atomic.Bool // tmux knows no paste-buffer -S, and pastes control characters as they are

	mu      sync.Mutex
	pending []*cmdEntry
	subs    map[string][]*subscriber
	closed  bool

	events func(line string) // notification lines outside blocks
}

// openStream attaches a control mode client to the session.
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
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &sessionStream{
		cmd:    cmd,
		stdin:  stdin,
		done:   make(chan struct{}),
		subs:   map[string][]*subscriber{},
		events: events,
	}
	go s.readLoop(bufio.NewReaderSize(stdout, 256<<10))
	return s, nil
}

func (s *sessionStream) Done() <-chan struct{} { return s.done }

func (s *sessionStream) readLoop(r *bufio.Reader) {
	defer s.finish()
	var (
		inBlock bool
		endH    string
		errH    string
		isCmd   bool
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
					if isCmd {
						s.deliver(lines, line == errH)
					}
					lines = nil
				default:
					lines = append(lines, line)
				}
			case strings.HasPrefix(line, "%begin "):
				args := strings.TrimPrefix(line, "%begin ")
				inBlock, endH, errH = true, "%end "+args, "%error "+args
				isCmd = strings.HasSuffix(args, " 1")
				lines = nil
			case strings.HasPrefix(line, "%exit"):
				return
			default:
				if id, data, ok := ParseOutputNotification(line); ok {
					s.dispatch(id, data)
					break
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
func (s *sessionStream) send(line string, entries []*cmdEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errNotSent
	}
	if _, err := io.WriteString(s.stdin, line+"\n"); err != nil {
		return errNotSent
	}
	s.pending = append(s.pending, entries...)
	return nil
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
	const sep = "\x1f"
	info := strings.Join([]string{
		"#{pane_width}", "#{pane_height}", "#{cursor_x}", "#{cursor_y}", "#{cursor_flag}",
		"#{alternate_on}", "#{alternate_saved_x}", "#{alternate_saved_y}",
		"#{bracket_paste_flag}", "#{mouse_any_flag}", "#{mouse_sgr_flag}", "#{mouse_button_flag}", "#{mouse_all_flag}",
		"#{history_size}",
	}, sep)
	t := tq(paneID)
	res, err := s.batch(ctx, []string{
		"display-message -p -t " + t + " " + tq(info),
		"capture-pane -p -e -C -t " + t + " -S -" + strconv.Itoa(captureHistoryLines) + " -E -1",
		"capture-pane -a -q -p -e -C -t " + t,
		"capture-pane -p -e -C -t " + t,
	}, func() { sub.active.Store(true) })
	if err != nil {
		cancel()
		return PaneCapture{}, nil, err
	}
	if res[0].err != nil {
		cancel()
		return PaneCapture{}, nil, res[0].err
	}
	if res[3].err != nil {
		cancel()
		return PaneCapture{}, nil, res[3].err
	}
	if len(res[0].lines) == 0 {
		cancel()
		return PaneCapture{}, nil, fmt.Errorf("tmux: no pane info for %s", paneID)
	}
	f := strings.Split(res[0].lines[0], sep)
	if len(f) < 14 {
		cancel()
		return PaneCapture{}, nil, fmt.Errorf("tmux: pane info for %s has %d fields", paneID, len(f))
	}
	atoi := func(i int) int { n, _ := strconv.Atoi(f[i]); return n }
	flag := func(i int) bool { return f[i] != "" && f[i] != "0" }
	c := PaneCapture{
		Width: atoi(0), Height: atoi(1), CursorX: atoi(2), CursorY: atoi(3), CursorVisible: flag(4),
		AlternateOn: flag(5), SavedCursorX: atoi(6), SavedCursorY: atoi(7),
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
		c.NormalVisible = rows(res[2].lines, c.Height)
		c.AltVisible = rows(res[3].lines, c.Height)
	} else {
		c.NormalVisible = rows(res[3].lines, c.Height)
		if n := min(atoi(13), captureHistoryLines); n > 0 && res[1].err == nil {
			h := res[1].lines
			if len(h) > n {
				h = h[len(h)-n:]
			}
			for _, l := range h {
				c.History = append(c.History, unescapeCapture(l))
			}
		}
	}
	return c, cancel, nil
}

// pasteFrom is the size from which input goes into a pane through a tmux
// buffer rather than key by key: tmux takes ~30 ms to type 4 KiB, and ~3 ms
// to paste it. Like tmux's own paste, it goes to the program even when the
// pane is in a mode such as copy mode, which typed keys would drive.
const pasteFrom = 256

var pastes atomic.Uint64

// SendBytes types data into the pane, or pastes it when it is long.
func (s *sessionStream) SendBytes(ctx context.Context, paneID string, data []byte) error {
	if len(data) >= pasteFrom && bytes.IndexByte(data, 0) < 0 { // a tmux string holds no NUL
		return s.paste(ctx, paneID, data)
	}
	return sendBytes(ctx, paneID, data, func(ctx context.Context, cmd string) error {
		_, err := s.exec(ctx, cmd)
		return err
	})
}

func (s *sessionStream) paste(ctx context.Context, paneID string, data []byte) error {
	const chunk = 32 << 10
	for len(data) > 0 {
		n := min(len(data), chunk)
		buf := tq(fmt.Sprintf("herdrex-%d-%d", os.Getpid(), pastes.Add(1)))
		flags := "-dS" // -S keeps control characters, which tmux 3.6 and later replace
		if s.noRawPaste.Load() {
			flags = "-d"
		}
		res, err := s.batch(ctx, []string{
			"set-buffer -b " + buf + " " + dq(data[:n]),
			"paste-buffer " + flags + " -r -b " + buf + " -t " + tq(paneID),
		}, nil)
		if err != nil {
			return err
		}
		if res[0].err != nil {
			if msg := res[0].err.Error(); flags == "-dS" && (strings.Contains(msg, "unknown flag -S") || strings.Contains(msg, "usage: paste-buffer")) {
				s.noRawPaste.Store(true)
				continue
			}
			return res[0].err
		}
		if res[1].err != nil {
			s.exec(ctx, "delete-buffer -b "+buf)
			return res[1].err
		}
		data = data[n:]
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
		if c >= ' ' && c < 0x7f && c != '"' && c != '\\' && c != '$' {
			sb.WriteByte(c)
			continue
		}
		sb.Write([]byte{'\\', '0' + c>>6, '0' + c>>3&7, '0' + c&7})
	}
	sb.WriteByte('"')
	return sb.String()
}

// ResizeWindow sets the size this client gives the window.
func (s *sessionStream) ResizeWindow(ctx context.Context, windowID string, cols, rows uint16) error {
	_, err := s.exec(ctx, fmt.Sprintf("refresh-client -C %s", tq(fmt.Sprintf("%s:%dx%d", windowID, cols, rows))))
	return err
}

func (s *sessionStream) Close() error {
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

// sendBytes types data with send-keys -H, in chunks, through run.
func sendBytes(ctx context.Context, paneID string, data []byte, run func(context.Context, string) error) error {
	const chunk = 1024
	for len(data) > 0 {
		n := min(len(data), chunk)
		var b strings.Builder
		b.WriteString("send-keys -H -t ")
		b.WriteString(tq(paneID))
		for _, c := range data[:n] {
			fmt.Fprintf(&b, " %02x", c)
		}
		if err := run(ctx, b.String()); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// WatchTopology calls onEvent whenever sessions, windows or layouts change,
// until the server goes away or ctx ends. It fails at once when the server
// has no session to attach to. While it runs, the driver's commands go
// through its control client rather than a tmux process each.
func (d *CLIDriver) WatchTopology(ctx context.Context, sessionID string, onEvent func()) error {
	s, err := openStream(ctx, d.Target, sessionID, "ignore-size,no-detach-on-destroy,no-output", func(line string) {
		name, _, _ := strings.Cut(line, " ")
		switch {
		case name == "%sessions-changed", name == "%layout-change", name == "%pane-mode-changed",
			strings.HasPrefix(name, "%session-"), strings.HasPrefix(name, "%window-"), strings.HasPrefix(name, "%unlinked-window-"),
			name == "%client-session-changed":
			onEvent()
		}
	})
	if err != nil {
		return err
	}
	d.ctl.Store(s)
	defer func() {
		d.ctl.CompareAndSwap(s, nil)
		s.Close()
	}()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OpenSessionStream attaches a control mode client to a session.
func (d *CLIDriver) OpenSessionStream(ctx context.Context, sessionID string) (SessionStreamConn, error) {
	return openStream(ctx, d.Target, sessionID, "ignore-size,no-detach-on-destroy", nil)
}
