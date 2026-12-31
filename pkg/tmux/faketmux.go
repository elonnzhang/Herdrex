package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// FakeServer is a tmux server in memory, for tests of code that uses a
// Driver. It keeps sessions, windows, panes and their layouts, and delivers
// WriteOutput to the streams that watch a pane.
type FakeServer struct {
	// SocketPath and Host are what Ping reports.
	SocketPath string
	Host       string

	mu         sync.Mutex
	nextSess   int
	nextWin    int
	nextPane   int
	serverOpts map[string]string
	sessions   []*fakeSession
	windows    map[string]*fakeWindow
	panes      map[string]*fakePane
	streams    map[*fakeStream]struct{}
	watchers   map[int]func()
	nextW      int
	pings      int
	clients    []Client
	fgs        map[string]Foreground // pane id -> foreground, set by SetForeground
	fgErr      error
	fgReads    [][]string // the terminals of each Foregrounds call
}

type fakeSession struct {
	id      string
	name    string
	created int64
	opts    map[string]string
	env     map[string]string // session environment, inherited by its panes
	windows []string
	active  string
}

type fakeWindow struct {
	id      string
	session string
	name    string
	opts    map[string]string
	tree    *LayoutCell
	zoomed  bool
	active  string // active pane
	w, h    int
}

// FormatCall records the options passed to FakeServer.FormatPane.
type FormatCall struct {
	EscapeANSI      bool
	KeepSpaces      bool
	Unwrap          bool
	ScrollbackLines int
}

type fakePane struct {
	id         string
	window     string
	cwd        string
	argv       []string
	line       string
	env        map[string]string
	opts       map[string]string
	input      []byte
	output     []byte
	capture    PaneCapture
	title      string
	cleared    int
	pid        int
	command    string
	hasFormat  bool
	lastFormat FormatCall
}

// NewFakeServer returns an empty server.
func NewFakeServer() *FakeServer {
	return &FakeServer{
		SocketPath: "/tmp/fake-tmux.sock",
		serverOpts: map[string]string{},
		windows:    map[string]*fakeWindow{},
		panes:      map[string]*fakePane{},
		streams:    map[*fakeStream]struct{}{},
		watchers:   map[int]func(){},
	}
}

var _ Driver = (*FakeServer)(nil)

func (f *FakeServer) changed(fn func()) {
	f.mu.Lock()
	fn()
	resizes := f.resizesLocked()
	var ws []func()
	for _, w := range f.watchers {
		ws = append(ws, w)
	}
	f.mu.Unlock()
	for _, r := range resizes {
		r()
	}
	for _, w := range ws {
		w()
	}
}

func (f *FakeServer) Ping(context.Context) (ServerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	return ServerInfo{
		PID:          4242,
		SocketPath:   f.SocketPath,
		Version:      "3.8",
		Host:         f.Host,
		SessionOrder: f.serverOpts["@rex_session_order"],
	}, nil
}

func (f *FakeServer) newPaneLocked(win *fakeWindow, p SpawnParams) *fakePane {
	id := "%" + strconv.Itoa(f.nextPane)
	f.nextPane++
	// A pane inherits its session's environment; -e variables apply to this
	// pane only (new-session puts them in the session environment before the
	// first pane starts).
	env := map[string]string{}
	for _, s := range f.sessions {
		if s.id == win.session {
			for k, v := range s.env {
				env[k] = v
			}
			break
		}
	}
	for k, v := range p.Env {
		env[k] = v
	}
	pane := &fakePane{
		id: id, window: win.id, cwd: p.CWD, argv: slices.Clone(p.Argv), line: p.Line, env: env, opts: map[string]string{},
		capture: PaneCapture{Width: win.w, Height: win.h, CursorVisible: true},
	}
	f.panes[id] = pane
	return pane
}

func (f *FakeServer) newWindowLocked(sess *fakeSession, p SpawnParams) (*fakeWindow, *fakePane) {
	w, h := p.Width, p.Height
	if w <= 0 {
		w = defaultWidth
	}
	if h <= 0 {
		h = defaultHeight
	}
	win := &fakeWindow{id: "@" + strconv.Itoa(f.nextWin), session: sess.id, name: p.WindowName, opts: map[string]string{}, w: w, h: h}
	f.nextWin++
	f.windows[win.id] = win
	pane := f.newPaneLocked(win, p)
	win.tree = &LayoutCell{PaneID: pane.id}
	win.active = pane.id
	sess.windows = append(sess.windows, win.id)
	if sess.active == "" || !p.Detached {
		sess.active = win.id
	}
	return win, pane
}

func (f *FakeServer) sessionLocked(id string) (*fakeSession, error) {
	for _, s := range f.sessions {
		if s.id == id {
			return s, nil
		}
	}
	return nil, fmt.Errorf("can't find session: %s", id)
}

func (f *FakeServer) windowLocked(id string) (*fakeWindow, error) {
	if w := f.windows[id]; w != nil {
		return w, nil
	}
	return nil, fmt.Errorf("can't find window: %s", id)
}

func (f *FakeServer) paneLocked(id string) (*fakePane, error) {
	if p := f.panes[id]; p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("can't find pane: %s", id)
}

func (f *FakeServer) NewSession(_ context.Context, p SpawnParams) (SpawnResult, error) {
	var res SpawnResult
	var err error
	f.changed(func() {
		name := p.SessionName
		if name == "" {
			name = strconv.Itoa(f.nextSess)
		}
		for _, s := range f.sessions {
			if s.name == name {
				err = fmt.Errorf("duplicate session: %s", name)
				return
			}
		}
		env := map[string]string{}
		for k, v := range p.Env {
			env[k] = v
		}
		s := &fakeSession{id: "$" + strconv.Itoa(f.nextSess), name: name, created: int64(f.nextSess), opts: map[string]string{}, env: env}
		f.nextSess++
		f.sessions = append(f.sessions, s)
		win, pane := f.newWindowLocked(s, p)
		res = SpawnResult{SessionID: s.id, WindowID: win.id, PaneID: pane.id, CWD: pane.cwd}
	})
	return res, err
}

func (f *FakeServer) removeSessionLocked(s *fakeSession) {
	for _, wid := range slices.Clone(s.windows) {
		f.removeWindowLocked(wid)
	}
	f.sessions = slices.DeleteFunc(f.sessions, func(x *fakeSession) bool { return x == s })
	for st := range f.streams {
		if st.session == s.id {
			st.finish()
		}
	}
}

func (f *FakeServer) removeWindowLocked(id string) {
	win := f.windows[id]
	if win == nil {
		return
	}
	for _, pid := range win.tree.Leaves(nil) {
		delete(f.panes, pid)
	}
	delete(f.windows, id)
	for _, s := range f.sessions {
		s.windows = slices.DeleteFunc(s.windows, func(x string) bool { return x == id })
		if s.active == id {
			s.active = ""
			if len(s.windows) > 0 {
				s.active = s.windows[0]
			}
		}
	}
	for _, s := range slices.Clone(f.sessions) {
		if len(s.windows) == 0 {
			f.removeSessionLocked(s)
		}
	}
}

func (f *FakeServer) KillSession(_ context.Context, id string) error {
	var err error
	f.changed(func() {
		var s *fakeSession
		if s, err = f.sessionLocked(id); err == nil {
			f.removeSessionLocked(s)
		}
	})
	return err
}

func (f *FakeServer) RenameSession(_ context.Context, id, name string) error {
	var err error
	f.changed(func() {
		var s *fakeSession
		if s, err = f.sessionLocked(id); err == nil {
			s.name = name
		}
	})
	return err
}

func (f *FakeServer) SetOption(_ context.Context, scope, target, key, val string) error {
	var err error
	f.changed(func() {
		var m map[string]string
		switch scope {
		case "server":
			if f.serverOpts == nil {
				f.serverOpts = map[string]string{}
			}
			m = f.serverOpts
		case "session":
			var s *fakeSession
			if s, err = f.sessionLocked(target); err == nil {
				m = s.opts
			}
		case "window":
			var w *fakeWindow
			if w, err = f.windowLocked(target); err == nil {
				m = w.opts
			}
		case "pane":
			var p *fakePane
			if p, err = f.paneLocked(target); err == nil {
				m = p.opts
			}
		default:
			err = fmt.Errorf("unknown option scope %q", scope)
		}
		if err != nil {
			return
		}
		if val == "" {
			delete(m, key)
		} else {
			m[key] = val
		}
	})
	return err
}

func (f *FakeServer) UnsetEnvironment(_ context.Context, sessionID string, keys ...string) error {
	var err error
	f.changed(func() {
		var s *fakeSession
		if s, err = f.sessionLocked(sessionID); err != nil {
			return
		}
		for _, k := range keys {
			delete(s.env, k)
		}
	})
	return err
}

func (f *FakeServer) NewWindow(_ context.Context, p SpawnParams) (SpawnResult, error) {
	var res SpawnResult
	var err error
	f.changed(func() {
		var s *fakeSession
		if s, err = f.sessionLocked(p.SessionID); err != nil {
			return
		}
		if len(s.windows) > 0 {
			ref := f.windows[s.windows[0]]
			p.Width, p.Height = ref.w, ref.h
		}
		win, pane := f.newWindowLocked(s, p)
		res = SpawnResult{SessionID: s.id, WindowID: win.id, PaneID: pane.id, CWD: pane.cwd}
	})
	return res, err
}

func (f *FakeServer) KillWindow(_ context.Context, id string) error {
	var err error
	f.changed(func() {
		if _, err = f.windowLocked(id); err == nil {
			f.removeWindowLocked(id)
		}
	})
	return err
}

func (f *FakeServer) RenameWindow(_ context.Context, id, label string) error {
	var err error
	f.changed(func() {
		var w *fakeWindow
		if w, err = f.windowLocked(id); err == nil {
			w.name = label
		}
	})
	return err
}

func (f *FakeServer) SelectWindow(_ context.Context, sessionID, windowID string) error {
	var err error
	f.changed(func() {
		var s *fakeSession
		if s, err = f.sessionLocked(sessionID); err != nil {
			return
		}
		if !slices.Contains(s.windows, windowID) {
			err = fmt.Errorf("can't find window: %s", windowID)
			return
		}
		s.active = windowID
	})
	return err
}

func (f *FakeServer) MoveWindow(_ context.Context, src, win, dst, before string, focus bool) error {
	var err error
	f.changed(func() {
		var s, d *fakeSession
		if s, err = f.sessionLocked(src); err != nil {
			return
		}
		if d, err = f.sessionLocked(dst); err != nil {
			return
		}
		w, werr := f.windowLocked(win)
		if werr != nil || !slices.Contains(s.windows, win) {
			err = fmt.Errorf("can't find window: %s", win)
			return
		}
		if before != "" && !slices.Contains(d.windows, before) {
			err = fmt.Errorf("can't find window: %s", before)
			return
		}
		s.windows = slices.DeleteFunc(s.windows, func(x string) bool { return x == win })
		if s.active == win {
			s.active = ""
			if len(s.windows) > 0 {
				s.active = s.windows[0]
			}
		}
		at := len(d.windows)
		if before != "" {
			at = slices.Index(d.windows, before)
		}
		d.windows = slices.Insert(d.windows, at, win)
		w.session = d.id
		if focus || d.active == "" {
			d.active = win
		}
		if len(s.windows) == 0 && s != d {
			f.removeSessionLocked(s) // as tmux does, which also ends its control clients
		}
	})
	return err
}

func (f *FakeServer) ResizeWindow(_ context.Context, id string, cols, rows uint16) error {
	var err error
	f.changed(func() {
		var w *fakeWindow
		if w, err = f.windowLocked(id); err == nil {
			w.w, w.h = int(cols), int(rows)
			w.opts["window-size"] = "manual" // as tmux's resize-window does
		}
	})
	return err
}

func (f *FakeServer) WindowOption(_ context.Context, id, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, err := f.windowLocked(id)
	if err != nil {
		return "", err
	}
	return w.opts[key], nil
}

// SetClients sets the clients that Clients lists.
func (f *FakeServer) SetClients(cs []Client) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients = slices.Clone(cs)
}

func (f *FakeServer) Clients(context.Context) ([]Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.clients), nil
}

// insertLeafLocked splits the leaf anchor of tree with pane.
func insertLeaf(tree *LayoutCell, anchor, pane string, horizontal, before bool, percent int) bool {
	if tree == nil {
		return false
	}
	if tree.IsLeaf() {
		if tree.PaneID != anchor {
			return false
		}
		old := &LayoutCell{PaneID: tree.PaneID}
		nu := &LayoutCell{PaneID: pane}
		dir := "vertical"
		if horizontal {
			dir = "horizontal"
		}
		share := 0.5
		if percent > 0 && percent < 100 {
			share = float64(percent) / 100
		}
		*tree = LayoutCell{Direction: dir}
		if before {
			tree.Before, tree.After, tree.Ratio = nu, old, share
		} else {
			tree.Before, tree.After, tree.Ratio = old, nu, 1-share
		}
		return true
	}
	return insertLeaf(tree.Before, anchor, pane, horizontal, before, percent) || insertLeaf(tree.After, anchor, pane, horizontal, before, percent)
}

func removeLeaf(tree *LayoutCell, pane string) *LayoutCell {
	if tree == nil {
		return nil
	}
	if tree.IsLeaf() {
		if tree.PaneID == pane {
			return nil
		}
		return tree
	}
	b, a := removeLeaf(tree.Before, pane), removeLeaf(tree.After, pane)
	switch {
	case b == nil:
		return a
	case a == nil:
		return b
	}
	tree.Before, tree.After = b, a
	return tree
}

func swapLeaf(tree *LayoutCell, a, b string) {
	if tree == nil {
		return
	}
	if tree.IsLeaf() {
		switch tree.PaneID {
		case a:
			tree.PaneID = b
		case b:
			tree.PaneID = a
		}
		return
	}
	swapLeaf(tree.Before, a, b)
	swapLeaf(tree.After, a, b)
}

func (f *FakeServer) SplitWindow(_ context.Context, p SpawnParams) (SpawnResult, error) {
	var res SpawnResult
	var err error
	f.changed(func() {
		var target *fakePane
		if target, err = f.paneLocked(p.TargetPane); err != nil {
			return
		}
		win := f.windows[target.window]
		pane := f.newPaneLocked(win, p)
		if !insertLeaf(win.tree, target.id, pane.id, p.Horizontal, p.Before, p.Percent) {
			delete(f.panes, pane.id)
			err = errors.New("split failed")
			return
		}
		win.zoomed = false
		res = SpawnResult{SessionID: win.session, WindowID: win.id, PaneID: pane.id, CWD: pane.cwd}
	})
	return res, err
}

func (f *FakeServer) detachPaneLocked(p *fakePane) {
	win := f.windows[p.window]
	win.tree = removeLeaf(win.tree, p.id)
	win.zoomed = false
	if win.active == p.id && win.tree != nil {
		win.active = win.tree.Leaves(nil)[0]
	}
	if win.tree == nil {
		f.removeWindowLocked(win.id)
	}
}

func (f *FakeServer) KillPane(_ context.Context, id string) error {
	var err error
	f.changed(func() {
		var p *fakePane
		if p, err = f.paneLocked(id); err != nil {
			return
		}
		f.detachPaneLocked(p)
		delete(f.panes, id)
	})
	return err
}

// ExitPane makes the program of the pane end, as tmux sees it: the pane goes.
func (f *FakeServer) ExitPane(id string) error {
	return f.KillPane(context.Background(), id)
}

func (f *FakeServer) SelectPane(_ context.Context, id string, _ bool) error {
	var err error
	f.changed(func() {
		var p *fakePane
		if p, err = f.paneLocked(id); err == nil {
			f.windows[p.window].active = id
		}
	})
	return err
}

func (f *FakeServer) SwapPane(_ context.Context, src, dst string) error {
	var err error
	f.changed(func() {
		a, aerr := f.paneLocked(src)
		b, berr := f.paneLocked(dst)
		if err = errors.Join(aerr, berr); err != nil {
			return
		}
		wa, wb := f.windows[a.window], f.windows[b.window]
		if wa == wb {
			swapLeaf(wa.tree, a.id, b.id)
			wa.zoomed = false
			return
		}
		swapLeaf(wa.tree, a.id, b.id)
		swapLeaf(wb.tree, a.id, b.id)
		a.window, b.window = b.window, a.window
		if wa.active == a.id {
			wa.active = b.id
		}
		if wb.active == b.id {
			wb.active = a.id
		}
		wa.zoomed = false
		wb.zoomed = false
	})
	return err
}

func (f *FakeServer) JoinPane(_ context.Context, src, dst string, horizontal, before bool, percent int) error {
	var err error
	f.changed(func() {
		a, aerr := f.paneLocked(src)
		b, berr := f.paneLocked(dst)
		if err = errors.Join(aerr, berr); err != nil {
			return
		}
		if a == b {
			err = errors.New("source and target panes must be different")
			return
		}
		target := f.windows[b.window]
		f.detachPaneLocked(a)
		if f.windows[target.id] == nil {
			err = errors.New("target window vanished")
			return
		}
		a.window = target.id
		insertLeaf(target.tree, b.id, a.id, horizontal, before, percent)
		target.zoomed = false
	})
	return err
}

func (f *FakeServer) BreakPane(_ context.Context, src string) (string, error) {
	var id string
	var err error
	f.changed(func() {
		var p *fakePane
		if p, err = f.paneLocked(src); err != nil {
			return
		}
		old := f.windows[p.window]
		if len(old.tree.Leaves(nil)) < 2 {
			err = errors.New("can't break with only one pane")
			return
		}
		sess, _ := f.sessionLocked(old.session)
		f.detachPaneLocked(p)
		win := &fakeWindow{id: "@" + strconv.Itoa(f.nextWin), session: sess.id, opts: map[string]string{}, w: old.w, h: old.h}
		f.nextWin++
		f.windows[win.id] = win
		win.tree = &LayoutCell{PaneID: p.id}
		win.active = p.id
		p.window = win.id
		sess.windows = append(sess.windows, win.id)
		id = win.id
	})
	return id, err
}

func (f *FakeServer) ResizePane(_ context.Context, id, dir string, amount int) error {
	var err error
	f.changed(func() {
		var p *fakePane
		if p, err = f.paneLocked(id); err != nil {
			return
		}
		win := f.windows[p.window]
		horizontal := dir == "x" || dir == "L" || dir == "R"
		parent := parentOf(win.tree, id)
		if parent == nil {
			return
		}
		for parent != nil && (parent.Direction == "horizontal") != horizontal {
			parent = parentOf(win.tree, leafOrFirst(parent))
		}
		if parent == nil {
			return
		}
		dim := float64(max(win.h-1, 1))
		if horizontal {
			dim = float64(max(win.w-1, 1))
		}
		inBefore := slices.Contains(parent.Before.Leaves(nil), id)
		switch dir {
		case "x", "y":
			share := float64(amount) / dim
			if !inBefore {
				share = 1 - share
			}
			parent.Ratio = min(max(share, 0.05), 0.95)
		default:
			d := float64(amount) / dim
			if dir == "L" || dir == "U" {
				d = -d
			}
			if !inBefore {
				d = -d
			}
			parent.Ratio = min(max(parent.Ratio+d, 0.05), 0.95)
		}
	})
	return err
}

func leafOrFirst(c *LayoutCell) string { return c.Leaves(nil)[0] }

func parentOf(tree *LayoutCell, pane string) *LayoutCell {
	if tree == nil || tree.IsLeaf() {
		return nil
	}
	for _, k := range []*LayoutCell{tree.Before, tree.After} {
		if k.IsLeaf() && k.PaneID == pane {
			return tree
		}
	}
	if p := parentOf(tree.Before, pane); p != nil {
		return p
	}
	return parentOf(tree.After, pane)
}

func (f *FakeServer) SetZoom(_ context.Context, windowID, paneID string, want bool) error {
	var err error
	f.changed(func() {
		var w *fakeWindow
		if w, err = f.windowLocked(windowID); err != nil {
			return
		}
		if len(w.tree.Leaves(nil)) < 2 {
			return
		}
		if want {
			w.active = paneID
		}
		w.zoomed = want
	})
	return err
}

func (f *FakeServer) SendBytes(_ context.Context, paneID string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.paneLocked(paneID)
	if err != nil {
		return err
	}
	p.input = append(p.input, data...)
	return nil
}

func (f *FakeServer) Paste(_ context.Context, paneID string, data []byte) error {
	data = bytes.ReplaceAll(data, []byte{0}, nil)
	if len(data) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.paneLocked(paneID)
	if err != nil {
		return err
	}
	if p.capture.BracketPaste {
		p.input = append(p.input, "\x1b[200~"...)
		p.input = append(p.input, data...)
		p.input = append(p.input, "\x1b[201~"...)
		return nil
	}
	p.input = append(p.input, data...)
	return nil
}

func (f *FakeServer) FormatPane(_ context.Context, paneID string, escapeANSI, keepSpaces, unwrap bool, scrollbackLines int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.paneLocked(paneID)
	if err != nil {
		return "", err
	}
	p.hasFormat = true
	p.lastFormat = FormatCall{EscapeANSI: escapeANSI, KeepSpaces: keepSpaces, Unwrap: unwrap, ScrollbackLines: scrollbackLines}
	return string(p.output), nil
}

// LastFormat returns the arguments of the most recent FormatPane call for paneID.
func (f *FakeServer) LastFormat(paneID string) (FormatCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.panes[paneID]; p != nil && p.hasFormat {
		return p.lastFormat, true
	}
	return FormatCall{}, false
}

func (f *FakeServer) ClearHistory(_ context.Context, paneID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.paneLocked(paneID)
	if err != nil {
		return err
	}
	p.cleared++
	return nil
}

func (f *FakeServer) Close() error { return nil }

func (f *FakeServer) WatchTopology(ctx context.Context, _ string, onEvent func()) error {
	f.mu.Lock()
	if len(f.sessions) == 0 {
		f.mu.Unlock()
		return errors.New("no sessions")
	}
	id := f.nextW
	f.nextW++
	f.watchers[id] = onEvent
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.watchers, id)
		f.mu.Unlock()
	}()
	<-ctx.Done()
	return ctx.Err()
}

type cellGeom struct{ x, y, w, h int }

func (f *FakeServer) geometry(c *LayoutCell, g cellGeom, out map[string]cellGeom) {
	if c.IsLeaf() {
		out[c.PaneID] = g
		return
	}
	if c.Direction == "horizontal" {
		w1 := int(float64(g.w-1)*c.Ratio + 0.5)
		f.geometry(c.Before, cellGeom{g.x, g.y, w1, g.h}, out)
		f.geometry(c.After, cellGeom{g.x + w1 + 1, g.y, g.w - 1 - w1, g.h}, out)
		return
	}
	h1 := int(float64(g.h-1)*c.Ratio + 0.5)
	f.geometry(c.Before, cellGeom{g.x, g.y, g.w, h1}, out)
	f.geometry(c.After, cellGeom{g.x, g.y + h1 + 1, g.w, g.h - 1 - h1}, out)
}

func (f *FakeServer) layoutString(c *LayoutCell, g cellGeom) string {
	head := fmt.Sprintf("%dx%d,%d,%d", g.w, g.h, g.x, g.y)
	if c.IsLeaf() {
		return head + "," + strings.TrimPrefix(c.PaneID, "%")
	}
	if c.Direction == "horizontal" {
		w1 := int(float64(g.w-1)*c.Ratio + 0.5)
		return head + "{" + f.layoutString(c.Before, cellGeom{g.x, g.y, w1, g.h}) + "," +
			f.layoutString(c.After, cellGeom{g.x + w1 + 1, g.y, g.w - 1 - w1, g.h}) + "}"
	}
	h1 := int(float64(g.h-1)*c.Ratio + 0.5)
	return head + "[" + f.layoutString(c.Before, cellGeom{g.x, g.y, g.w, h1}) + "," +
		f.layoutString(c.After, cellGeom{g.x, g.y + h1 + 1, g.w, g.h - 1 - h1}) + "]"
}

func (f *FakeServer) Snapshot(context.Context) (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := Snapshot{Host: f.Host, SessionOrder: parseSessionOrder(f.serverOpts["@rex_session_order"])}
	for _, s := range f.sessions {
		snap.Sessions = append(snap.Sessions, Session{ID: s.id, Name: s.name, Created: s.created, RexLabel: s.opts["@rex_session_label"], RexSyncedName: s.opts["@rex_synced_name"], RexSessionID: s.opts["@rex_session_id"]})
		for i, wid := range s.windows {
			w := f.windows[wid]
			full := cellGeom{0, 0, w.w, w.h}
			snap.Windows = append(snap.Windows, Window{
				ID: w.id, SessionID: s.id, Index: i, Name: w.name, Active: s.active == w.id, Width: w.w, Height: w.h,
				Zoomed: w.zoomed, Layout: "f91d," + f.layoutString(w.tree, full), RexWinKey: w.opts["@rex_win_key"],
			})
			geo := map[string]cellGeom{}
			f.geometry(w.tree, full, geo)
			for pi, pid := range w.tree.Leaves(nil) {
				p := f.panes[pid]
				g := geo[pid]
				z, _ := strconv.Atoi(p.opts["@rex_float_z"])
				snap.Panes = append(snap.Panes, Pane{
					ID: pid, SessionID: s.id, WindowID: w.id, Index: pi, Active: w.active == pid, Width: g.w, Height: g.h, Left: g.x, Top: g.y,
					Title: p.title, CurrentPath: p.cwd, StartCommand: strings.Join(p.argv, " "), PID: p.pid, CurrentCommand: p.command,
					AlternateOn: p.capture.AlternateOn, BracketPaste: p.capture.BracketPaste, MouseAny: p.capture.MouseAny,
					RexLabel: p.opts["@rex_label"], RexBlockID: p.opts["@rex_block_id"], FloatParent: p.opts["@rex_float_parent"], FloatLayer: p.opts["@rex_float_layer"],
					FloatBounds: p.opts["@rex_float_bounds"], FloatMinimized: p.opts["@rex_float_min"] == "1", FloatZ: z,
					TTY: fakeTTY(pid),
				})
			}
		}
	}
	return snap, nil
}

func (f *FakeServer) PaneProcesses(ctx context.Context) ([]Pane, error) {
	snap, err := f.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	panes := make([]Pane, len(snap.Panes))
	for i, p := range snap.Panes {
		panes[i] = Pane{ID: p.ID, SessionID: p.SessionID, PID: p.PID, CurrentCommand: p.CurrentCommand, CurrentPath: p.CurrentPath, TTY: p.TTY, Dead: p.Dead}
	}
	return panes, nil
}

// SetPaneProcess sets the pane's pane_pid and pane_current_command.
func (f *FakeServer) SetPaneProcess(paneID string, pid int, command string) {
	f.changed(func() {
		if p := f.panes[paneID]; p != nil {
			p.pid, p.command = pid, command
		}
	})
}

// fakeTTY is the terminal of a fake pane: /dev/ttys<number of its id>.
func fakeTTY(paneID string) string { return "/dev/ttys" + strings.TrimPrefix(paneID, "%") }

// SetForeground makes fg the foreground process of the pane's terminal, as
// Foregrounds reports it; a zero fg takes it out.
func (f *FakeServer) SetForeground(paneID string, fg Foreground) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fgs == nil {
		f.fgs = map[string]Foreground{}
	}
	if fg == (Foreground{}) {
		delete(f.fgs, paneID)
		return
	}
	f.fgs[paneID] = fg
}

// SetForegroundsError makes Foregrounds fail with err, as a ps that is
// missing would; nil undoes it.
func (f *FakeServer) SetForegroundsError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fgErr = err
}

// ForegroundReads lists the terminals of each Foregrounds call, sorted.
func (f *FakeServer) ForegroundReads() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.fgReads))
	for i, r := range f.fgReads {
		out[i] = slices.Clone(r)
	}
	return out
}

func (f *FakeServer) Foregrounds(_ context.Context, ttys []string) (map[string]Foreground, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(ttys) == 0 {
		return map[string]Foreground{}, nil
	}
	read := slices.Sorted(slices.Values(ttys))
	f.fgReads = append(f.fgReads, read)
	if f.fgErr != nil {
		return nil, f.fgErr
	}
	out := map[string]Foreground{}
	for id, fg := range f.fgs {
		if slices.Contains(read, fakeTTY(id)) {
			out[fakeTTY(id)] = fg
		}
	}
	return out, nil
}

// Input returns what was typed into the pane.
func (f *FakeServer) Input(paneID string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.panes[paneID]; p != nil {
		return slices.Clone(p.input)
	}
	return nil
}

// Spawned reports how the pane was started.
func (f *FakeServer) Spawned(paneID string) (cwd string, argv []string, line string, env map[string]string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.panes[paneID]
	if p == nil {
		return "", nil, "", nil, false
	}
	return p.cwd, slices.Clone(p.argv), p.line, p.env, true
}

// SessionEnv returns a copy of the native session's environment, or nil
// when the session does not exist.
func (f *FakeServer) SessionEnv(sessionID string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.id == sessionID {
			return maps.Clone(s.env)
		}
	}
	return nil
}

// Option reads a user option of a server, pane, window or session.
func (f *FakeServer) Option(scope, target, key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch scope {
	case "server":
		return f.serverOpts[key]
	case "pane":
		if p := f.panes[target]; p != nil {
			return p.opts[key]
		}
	case "window":
		if w := f.windows[target]; w != nil {
			return w.opts[key]
		}
	case "session":
		for _, s := range f.sessions {
			if s.id == target {
				return s.opts[key]
			}
		}
	}
	return ""
}

// SetCapture sets what a viewer sees of the pane when it attaches.
func (f *FakeServer) SetCapture(paneID string, c PaneCapture) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.panes[paneID]; p != nil {
		p.capture = c
	}
}

// SetPaneTitle sets the title tmux reports for the pane.
func (f *FakeServer) SetPaneTitle(paneID, title string) {
	f.changed(func() {
		if p := f.panes[paneID]; p != nil {
			p.title = title
		}
	})
}

// WriteOutput makes the pane's program write data, which every stream
// subscribed to the pane receives.
func (f *FakeServer) WriteOutput(paneID string, data []byte) {
	f.mu.Lock()
	p := f.panes[paneID]
	if p == nil {
		f.mu.Unlock()
		return
	}
	p.output = append(p.output, data...)
	trackModes(&p.capture, data)
	var subs []func([]byte)
	for st := range f.streams {
		for _, s := range st.subs[paneID] {
			subs = append(subs, s.out)
		}
	}
	f.mu.Unlock()
	for _, fn := range subs {
		fn(slices.Clone(data))
	}
}

// resizesLocked lists the calls that tell the streams' subscribers their
// panes' new sizes, as tmux's %layout-change does.
func (f *FakeServer) resizesLocked() []func() {
	var calls []func()
	geo := map[string]cellGeom{}
	for _, w := range f.windows {
		f.geometry(w.tree, cellGeom{0, 0, w.w, w.h}, geo)
	}
	for st := range f.streams {
		for pid, subs := range st.subs {
			g, ok := geo[pid]
			if !ok {
				continue
			}
			for _, s := range subs {
				if s.resize == nil || s.size == [2]int{g.w, g.h} {
					continue
				}
				s.size = [2]int{g.w, g.h}
				fn := s.resize
				calls = append(calls, func() { fn(g.w, g.h) })
			}
		}
	}
	return calls
}

// trackModes follows the DEC private modes and resets in data, as tmux does
// for a pane, so that a viewer that attaches later sees them.
func trackModes(c *PaneCapture, data []byte) {
	s := string(data)
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			continue
		}
		if strings.HasPrefix(s[i:], "\x1bc") {
			c.BracketPaste, c.MouseAny, c.AlternateOn = false, false, false
			continue
		}
		if !strings.HasPrefix(s[i:], "\x1b[?") {
			continue
		}
		j := i + 3
		for j < len(s) && (s[j] == ';' || s[j] >= '0' && s[j] <= '9') {
			j++
		}
		if j >= len(s) || (s[j] != 'h' && s[j] != 'l') {
			continue
		}
		on := s[j] == 'h'
		for _, n := range strings.Split(s[i+3:j], ";") {
			switch n {
			case "2004":
				c.BracketPaste = on
			case "1000", "1002", "1003":
				c.MouseAny = on
			case "1049", "47", "1047":
				c.AlternateOn = on
			}
		}
		i = j
	}
}

// ClearedHistory counts the clear-history calls the pane got.
func (f *FakeServer) ClearedHistory(paneID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.panes[paneID]; p != nil {
		return p.cleared
	}
	return 0
}

type fakeSub struct {
	out    func([]byte)
	resize func(cols, rows int)
	size   [2]int // the size resize last gave
}

type fakeStream struct {
	f       *FakeServer
	session string
	subs    map[string][]*fakeSub
	done    chan struct{}
	once    sync.Once
	resizes [][3]any
}

func (s *fakeStream) finish() { s.once.Do(func() { close(s.done) }) }

func (f *FakeServer) OpenSessionStream(_ context.Context, sessionID string) (SessionStreamConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.sessionLocked(sessionID); err != nil {
		return nil, err
	}
	st := &fakeStream{f: f, session: sessionID, subs: map[string][]*fakeSub{}, done: make(chan struct{})}
	f.streams[st] = struct{}{}
	return st, nil
}

func (s *fakeStream) SubscribeAndCapture(_ context.Context, paneID string, onOutput func([]byte), onResize func(cols, rows int)) (PaneCapture, func(), error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	p, err := s.f.paneLocked(paneID)
	if err != nil {
		return PaneCapture{}, nil, err
	}
	c := p.capture
	if len(c.NormalVisible) == 0 && len(p.output) > 0 {
		c.NormalVisible = [][]byte{slices.Clone(p.output)}
	}
	win := s.f.windows[p.window]
	if c.Width == 0 {
		c.Width = win.w
	}
	if c.Height == 0 {
		c.Height = win.h
	}
	sub := &fakeSub{out: onOutput, resize: onResize, size: [2]int{c.Width, c.Height}}
	s.subs[paneID] = append(s.subs[paneID], sub)
	cancel := func() {
		s.f.mu.Lock()
		defer s.f.mu.Unlock()
		sub.out, sub.resize = func([]byte) {}, nil
	}
	return c, cancel, nil
}

func (s *fakeStream) SendBytes(ctx context.Context, paneID string, data []byte) error {
	return s.f.SendBytes(ctx, paneID, data)
}

func (s *fakeStream) Paste(ctx context.Context, paneID string, data []byte) error {
	return s.f.Paste(ctx, paneID, data)
}

func (s *fakeStream) ResizeWindow(_ context.Context, windowID string, cols, rows uint16) error {
	var err error
	s.f.changed(func() {
		s.resizes = append(s.resizes, [3]any{windowID, cols, rows})
		var w *fakeWindow
		if w, err = s.f.windowLocked(windowID); err == nil && w.opts["window-size"] != "manual" {
			w.w, w.h = int(cols), int(rows)
		}
	})
	return err
}

func (s *fakeStream) Done() <-chan struct{} { return s.done }

func (s *fakeStream) Close() error {
	s.f.mu.Lock()
	delete(s.f.streams, s)
	s.f.mu.Unlock()
	s.finish()
	return nil
}

// WindowSize reports the size of a window.
func (f *FakeServer) WindowSize(windowID string) (cols, rows int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w := f.windows[windowID]; w != nil {
		return w.w, w.h
	}
	return 0, 0
}

// OpenStreams counts the open session streams.
func (f *FakeServer) OpenStreams() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streams)
}
