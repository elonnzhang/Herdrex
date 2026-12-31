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
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxFakeExecStdout = 8 << 20
	maxFakeExecStderr = 1 << 20
)

var validHCName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

type fakeViewer struct {
	conn         *fakeConn
	ch           uint32
	observe      bool
	resizeNotify bool
	credit       int64
	focused      bool
	facts        []json.RawMessage
}

type fakeTerm struct {
	term          Terminal
	env           map[string]string
	outliveParent bool
	noNotify      bool
	history       []string
	screen        []byte
	input         []byte
	resizes       [][2]uint16
	cols, rows    uint16
	viewers       []*fakeViewer
}

type fakeDoc struct {
	version uint64
	value   json.RawMessage
}

type fakeConn struct {
	nc  net.Conn
	wmu sync.Mutex
}

func (fc *fakeConn) send(f Frame) error {
	fc.wmu.Lock()
	defer fc.wmu.Unlock()
	return WriteFrame(fc.nc, f)
}

type fakeEventSub struct {
	conn   *fakeConn
	ch     uint32
	credit int64
}

// FakeServer is an in-process herdr-core (hc) test server speaking the real
// hello {framed: true} + 9-byte binary framed protocol on a Unix socket.
type FakeServer struct {
	sock    string
	tempDir string
	coreID  string
	ln      net.Listener
	ctx     context.Context
	cancel  context.CancelFunc

	mu        sync.Mutex
	strictCWD bool
	exitNext  bool
	nextTerm  map[string]int // machine -> counter
	nextCh    uint32
	seq       uint64
	terms     map[string]*fakeTerm
	order     []string
	machines  map[string]Machine
	docs      map[string]*fakeDoc
	puts      map[string][]byte
	subs      []*fakeEventSub
	conns     map[net.Conn]struct{}
	closed    bool
	// EarlyPaintBeforeReply sends a terminal's first paint frame before the
	// channel=0 attach RPC reply, to test early-frame buffering.
	EarlyPaintBeforeReply bool
	// DefaultCWD is applied to terminal.run requests that omit cwd.
	DefaultCWD string
}

// NewFakeServer starts a FakeServer listening on a Unix socket in dir.
// When dir yields a path near the Unix sun_path limit (104 bytes on macOS),
// a short directory under /tmp is created and removed by Close.
func NewFakeServer(dir string) (*FakeServer, error) {
	sock := filepath.Join(dir, "hc.sock")
	var tempDir string
	if len(sock) > 96 {
		d, err := os.MkdirTemp("/tmp", "hcf-")
		if err != nil {
			return nil, err
		}
		tempDir = d
		sock = filepath.Join(d, "hc.sock")
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	fs := &FakeServer{
		sock:     sock,
		tempDir:  tempDir,
		coreID:   "core-test-0001",
		ln:       ln,
		ctx:      ctx,
		cancel:   cancel,
		nextTerm: map[string]int{},
		nextCh:   1,
		terms:    map[string]*fakeTerm{},
		machines: map[string]Machine{},
		docs:     map[string]*fakeDoc{},
		puts:     map[string][]byte{},
		conns:    map[net.Conn]struct{}{},
	}
	go fs.acceptLoop()
	return fs, nil
}

func (fs *FakeServer) Socket() string { return fs.sock }
func (fs *FakeServer) CoreID() string { return fs.coreID }

func (fs *FakeServer) Close() error {
	fs.cancel()
	fs.mu.Lock()
	fs.closed = true
	for nc := range fs.conns {
		_ = nc.Close()
	}
	fs.mu.Unlock()
	err := fs.ln.Close()
	_ = os.Remove(fs.sock)
	if fs.tempDir != "" {
		_ = os.RemoveAll(fs.tempDir)
	}
	return err
}

// ExitNextRun makes the next successfully started terminal exit before
// terminal.run replies, as a short-lived command can.
func (fs *FakeServer) ExitNextRun() {
	fs.mu.Lock()
	fs.exitNext = true
	fs.mu.Unlock()
}

// SetStrictCWD makes terminal.run refuse a local cwd that does not exist,
// as hc does.
func (fs *FakeServer) SetStrictCWD(on bool) {
	fs.mu.Lock()
	fs.strictCWD = on
	fs.mu.Unlock()
}

// AddMachine registers a remote machine in machine.list.
func (fs *FakeServer) AddMachine(m Machine) {
	fs.mu.Lock()
	fs.machines[m.Name] = m
	fs.mu.Unlock()
	fs.emitEvent("machine.changed", m.Name)
}

// RemoveMachine removes a remote machine from machine.list.
func (fs *FakeServer) RemoveMachine(name string) {
	fs.mu.Lock()
	delete(fs.machines, name)
	fs.mu.Unlock()
	fs.emitEvent("machine.removed", name)
}

// AddTerminal inserts a terminal directly into the fake core and emits an event.
func (fs *FakeServer) AddTerminal(t Terminal) string {
	fs.mu.Lock()
	m := t.MachineName()
	if t.ID == "" && t.Address == "" {
		fs.nextTerm[m]++
		id := "t" + strconv.Itoa(fs.nextTerm[m])
		t.ID = id
		if m != "" {
			t.Address = m + "/" + id
		} else {
			t.Address = id
		}
	} else {
		if t.Address == "" {
			if m != "" {
				t.Address = m + "/" + t.ID
			} else {
				t.Address = t.ID
			}
		}
		if t.ID == "" {
			t.ID = t.LocalID()
		}
	}
	if t.State == "" {
		t.State = "live"
	}
	ft := &fakeTerm{
		term:   t,
		cols:   80,
		rows:   24,
		screen: []byte("ready " + t.Address + "\r\n"),
	}
	fs.terms[t.Address] = ft
	if !slices.Contains(fs.order, t.Address) {
		fs.order = append(fs.order, t.Address)
	}
	fs.mu.Unlock()
	fs.emitEvent("terminal.created", t.Address)
	return t.Address
}

// SetHistory sets simulated scrollback lines for addr.
func (fs *FakeServer) SetHistory(addr string, lines []string) {
	fs.mu.Lock()
	if ft := fs.terms[addr]; ft != nil {
		ft.history = slices.Clone(lines)
	}
	fs.mu.Unlock()
}

// SetScreen replaces the initial first-paint bytes for addr.
func (fs *FakeServer) SetScreen(addr string, b []byte) {
	fs.mu.Lock()
	if ft := fs.terms[addr]; ft != nil {
		ft.screen = bytes.Clone(b)
	}
	fs.mu.Unlock()
}

// UpdateTerminal mutates a terminal's metadata and emits an update event.
func (fs *FakeServer) UpdateTerminal(addr string, fn func(*Terminal)) {
	fs.mu.Lock()
	ft := fs.terms[addr]
	if ft != nil {
		fn(&ft.term)
	}
	fs.mu.Unlock()
	if ft != nil {
		fs.emitEvent("terminal.updated", addr)
	}
}

// TermEnv returns a copy of the environment map passed to terminal.run for addr.
func (fs *FakeServer) TermEnv(addr string) map[string]string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ft := fs.terms[addr]
	if ft == nil {
		return nil
	}
	return maps.Clone(ft.env)
}

// WriteOutput sends live VT bytes to all attached viewers of addr.
func (fs *FakeServer) WriteOutput(addr string, data []byte) {
	fs.mu.Lock()
	ft := fs.terms[addr]
	if ft == nil {
		fs.mu.Unlock()
		return
	}
	ft.screen = append(ft.screen, data...)
	viewers := slices.Clone(ft.viewers)
	fs.mu.Unlock()
	for _, v := range viewers {
		_ = v.conn.send(Frame{Channel: v.ch, Kind: KindData, Payload: data})
	}
}

// ExitTerminal marks addr finished with code/signal, applies parent notification
// and child cascade rules, closes viewers, and emits an event.
func (fs *FakeServer) ExitTerminal(addr string, code int, signal string) {
	var closes []*fakeViewer
	var parentAddr string
	var notifyMsg []byte
	var cascade []string

	fs.mu.Lock()
	ft := fs.terms[addr]
	if ft == nil || ft.term.State == "finished" {
		fs.mu.Unlock()
		return
	}
	ft.term.State = "finished"
	if signal != "" {
		ft.term.Signal = SignalString(signal)
	} else {
		c := code
		ft.term.ExitCode = &c
	}
	now := time.Now().UnixMilli()
	ft.term.FinishedMS = &now
	closes = slices.Clone(ft.viewers)
	ft.viewers = nil

	if ft.term.Parent != "" && !ft.noNotify {
		if p := fs.terms[ft.term.Parent]; p != nil && p.term.State == "live" {
			parentAddr = p.term.Address
			notifyMsg = fmt.Appendf(nil, `<hc from="%s">exited</hc>`, addr)
			p.input = append(p.input, notifyMsg...)
		}
	}
	for _, other := range fs.terms {
		if other.term.State == "live" && other.term.Parent == addr && !other.outliveParent {
			cascade = append(cascade, other.term.Address)
		}
	}
	fs.mu.Unlock()

	for _, v := range closes {
		_ = v.conn.send(Frame{Channel: v.ch, Kind: KindClose, Payload: []byte("exited")})
	}
	if parentAddr != "" {
		fs.WriteOutput(parentAddr, notifyMsg)
	}
	fs.emitEvent("terminal.exited", addr)
	for _, child := range cascade {
		fs.ExitTerminal(child, 0, "SIGHUP")
	}
}

// Input returns all interactive input bytes received for addr.
func (fs *FakeServer) Input(addr string) []byte {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if ft := fs.terms[addr]; ft != nil {
		return bytes.Clone(ft.input)
	}
	return nil
}

// ResizeHistory returns all [cols, rows] resizes applied to addr.
func (fs *FakeServer) ResizeHistory(addr string) [][2]uint16 {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if ft := fs.terms[addr]; ft != nil {
		return slices.Clone(ft.resizes)
	}
	return nil
}

// PutFiles returns a copy of files uploaded via terminal.put keyed by "addr:name".
func (fs *FakeServer) PutFiles() map[string][]byte {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	out := make(map[string][]byte, len(fs.puts))
	for k, v := range fs.puts {
		out[k] = bytes.Clone(v)
	}
	return out
}

// TerminalSnapshot returns a copy of addr's current Terminal struct.
func (fs *FakeServer) TerminalSnapshot(addr string) (Terminal, bool) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ft := fs.terms[addr]
	if ft == nil {
		return Terminal{}, false
	}
	t := ft.term
	t.Labels = t.Labels.Clone()
	return t, true
}

// TotalCredits returns the sum of credit bytes granted by clients on a channel.
func (fs *FakeServer) TotalCredits(addr string) int64 {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var sum int64
	if ft := fs.terms[addr]; ft != nil {
		for _, v := range ft.viewers {
			sum += v.credit
		}
	}
	return sum
}

func (fs *FakeServer) acceptLoop() {
	for {
		nc, err := fs.ln.Accept()
		if err != nil {
			return
		}
		fs.mu.Lock()
		if fs.closed {
			fs.mu.Unlock()
			_ = nc.Close()
			return
		}
		fs.conns[nc] = struct{}{}
		fs.mu.Unlock()
		go fs.serveConn(nc)
	}
}

func (fs *FakeServer) serveConn(nc net.Conn) {
	defer func() {
		fs.mu.Lock()
		delete(fs.conns, nc)
		fs.removeConnLocked(nc)
		fs.mu.Unlock()
		_ = nc.Close()
	}()
	br := bufio.NewReaderSize(nc, 64<<10)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil || req.Method != "hello" {
		return
	}
	reply, _ := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: mustJSON(HelloResult{
			Generation: 1,
			Core:       CoreInfo{ID: fs.coreID, Name: "fake-core", Version: "0.1.23"},
			Methods:    []string{"terminal.list", "terminal.get", "terminal.run", "terminal.kill", "terminal.rm", "terminal.label", "terminal.read", "terminal.attach", "terminal.put", "machine.list", "machine.exec", "events.subscribe", "doc.get", "doc.set"},
			Features:   []string{"attach", "events", "status", "resize_notifications", "automatic_input", "put_chunks"},
		}),
	})
	if _, err := nc.Write(append(reply, '\n')); err != nil {
		return
	}
	fc := &fakeConn{nc: nc}
	for {
		f, err := ReadFrame(br)
		if err != nil {
			return
		}
		if f.Channel == 0 && f.Kind == KindData {
			fs.handleRPC(fc, f.Payload)
			continue
		}
		fs.handleStreamFrame(fc, f)
	}
}

func (fs *FakeServer) removeConnLocked(nc net.Conn) {
	for _, ft := range fs.terms {
		ft.viewers = slices.DeleteFunc(ft.viewers, func(v *fakeViewer) bool { return v.conn.nc == nc })
	}
	fs.subs = slices.DeleteFunc(fs.subs, func(s *fakeEventSub) bool { return s.conn.nc == nc })
}

func (fs *FakeServer) handleStreamFrame(fc *fakeConn, f Frame) {
	switch f.Kind {
	case KindCredit:
		n, ok := DecodeCredit(f.Payload)
		if !ok {
			return
		}
		fs.mu.Lock()
		for _, ft := range fs.terms {
			for _, v := range ft.viewers {
				if v.conn == fc && v.ch == f.Channel {
					v.credit += int64(n)
				}
			}
		}
		for _, s := range fs.subs {
			if s.conn == fc && s.ch == f.Channel {
				s.credit += int64(n)
			}
		}
		fs.mu.Unlock()
	case KindData, KindAutomaticInput:
		fs.mu.Lock()
		for _, ft := range fs.terms {
			for _, v := range ft.viewers {
				if v.conn == fc && v.ch == f.Channel && !v.observe {
					ft.input = append(ft.input, f.Payload...)
				}
			}
		}
		fs.mu.Unlock()
	case KindResize:
		cols, rows, ok := DecodeResize(f.Payload)
		if !ok {
			return
		}
		var notify []*fakeViewer
		var screen []byte
		fs.mu.Lock()
		for _, ft := range fs.terms {
			for _, v := range ft.viewers {
				if v.conn == fc && v.ch == f.Channel && !v.observe {
					ft.cols, ft.rows = cols, rows
					ft.resizes = append(ft.resizes, [2]uint16{cols, rows})
					screen = bytes.Clone(ft.screen)
					for _, ov := range ft.viewers {
						if ov.resizeNotify {
							notify = append(notify, ov)
						}
					}
				}
			}
		}
		fs.mu.Unlock()
		for _, ov := range notify {
			_ = ov.conn.send(Frame{Channel: ov.ch, Kind: KindResize, Payload: EncodeResize(cols, rows)})
			if len(screen) > 0 {
				_ = ov.conn.send(Frame{Channel: ov.ch, Kind: KindData, Payload: screen})
			}
		}
	case KindFocus:
		focused := len(f.Payload) > 0 && f.Payload[0] != 0
		fs.mu.Lock()
		for _, ft := range fs.terms {
			for _, v := range ft.viewers {
				if v.conn == fc && v.ch == f.Channel {
					v.focused = focused
				}
			}
		}
		fs.mu.Unlock()
	case KindFacts:
		fs.mu.Lock()
		for _, ft := range fs.terms {
			for _, v := range ft.viewers {
				if v.conn == fc && v.ch == f.Channel {
					v.facts = append(v.facts, bytes.Clone(f.Payload))
				}
			}
		}
		fs.mu.Unlock()
	case KindClose:
		fs.mu.Lock()
		for _, ft := range fs.terms {
			ft.viewers = slices.DeleteFunc(ft.viewers, func(v *fakeViewer) bool {
				return v.conn == fc && v.ch == f.Channel
			})
		}
		fs.subs = slices.DeleteFunc(fs.subs, func(s *fakeEventSub) bool {
			return s.conn == fc && s.ch == f.Channel
		})
		fs.mu.Unlock()
	}
}

func (fs *FakeServer) handleRPC(fc *fakeConn, payload []byte) {
	var req struct {
		ID     uint64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return
	}
	sendOK := func(res any) {
		b, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: mustJSON(res)})
		_ = fc.send(Frame{Channel: 0, Kind: KindData, Payload: b})
	}
	sendErr := func(code int, kind, msg string) {
		b, _ := json.Marshal(rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: code, Message: msg, Data: mustJSON(map[string]string{"kind": kind})},
		})
		_ = fc.send(Frame{Channel: 0, Kind: KindData, Payload: b})
	}

	switch req.Method {
	case "terminal.list":
		var p ListParams
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		terms := []Terminal{}
		hiddenFinished := 0
		for _, addr := range fs.order {
			ft := fs.terms[addr]
			if ft == nil {
				continue
			}
			matched := true
			for k, v := range p.Labels {
				got, ok := ft.term.Labels[k]
				if !ok || got != v {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
			if !p.All && ft.term.State != "live" {
				if ft.term.State == "finished" {
					hiddenFinished++
				}
				continue
			}
			t := ft.term
			t.Labels = t.Labels.Clone()
			terms = append(terms, t)
		}
		machines := fs.machinesLocked()
		fs.mu.Unlock()
		sendOK(ListResult{Terminals: terms, HiddenFinished: hiddenFinished, Machines: machines})

	case "machine.list":
		fs.mu.Lock()
		machines := fs.machinesLocked()
		fs.mu.Unlock()
		sendOK(MachinesResult{Machines: machines})

	case "machine.exec":
		go fs.handleExec(req.Params, sendOK, sendErr)

	case "terminal.get":
		var p struct {
			Terminal string `json:"terminal"`
		}
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		if ft == nil {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		t := ft.term
		t.Labels = t.Labels.Clone()
		fs.mu.Unlock()
		sendOK(t)

	case "terminal.run":
		var p RunParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			sendErr(-32602, "invalid_params", err.Error())
			return
		}
		if p.Name != "" && !validHCName.MatchString(p.Name) {
			sendErr(-32602, "invalid_params", "invalid name: "+p.Name)
			return
		}
		fs.mu.Lock()
		if fs.strictCWD && p.On == "" && p.CWD != "" {
			if st, err := os.Stat(p.CWD); err != nil || !st.IsDir() {
				fs.mu.Unlock()
				sendErr(-32000, "spawn_failed", "cannot start: No such file or directory (os error 2)")
				return
			}
		}
		if p.On != "" {
			if _, ok := fs.machines[p.On]; !ok {
				fs.mu.Unlock()
				sendErr(-32004, "machine_unknown", "unknown machine: "+p.On)
				return
			}
		}
		if p.Name != "" {
			for _, ft := range fs.terms {
				if ft.term.State == "live" && ft.term.MachineName() == p.On && ft.term.Name == p.Name {
					fs.mu.Unlock()
					sendErr(-32005, "name_taken", "name already taken: "+p.Name)
					return
				}
			}
		}
		fs.nextTerm[p.On]++
		id := "t" + strconv.Itoa(fs.nextTerm[p.On])
		addr := id
		if p.On != "" {
			addr = p.On + "/" + id
		}
		labels := Labels{}
		for k, v := range p.Labels {
			if k == "" {
				continue
			}
			if v == "" {
				delete(labels, k)
			} else {
				labels[k] = v
			}
		}
		parent := p.Parent
		if p.NoParent {
			parent = ""
		}
		argv := p.Argv
		if len(argv) == 0 && p.Line != "" {
			argv = []string{"sh", "-c", p.Line}
		}
		if len(argv) == 0 {
			argv = []string{"zsh"}
		}
		cols, rows := uint16(80), uint16(24)
		if p.Size != nil && p.Size.Cols > 0 && p.Size.Rows > 0 {
			cols, rows = p.Size.Cols, p.Size.Rows
		}
		cwd := p.CWD
		if cwd == "" {
			cwd = fs.DefaultCWD
		}
		t := Terminal{
			ID:      id,
			Address: addr,
			Host:    p.On,
			Name:    p.Name,
			Argv:    argv,
			CWD:     cwd,
			Parent:  parent,
			Labels:  labels,
			State:   "live",
			Keep:    p.Keep,
			PID:     1000 + fs.nextTerm[p.On],
			Foreground: &Foreground{
				PID:  1000 + fs.nextTerm[p.On],
				Name: filepath.Base(argv[0]),
				CWD:  cwd,
			},
		}
		fs.terms[addr] = &fakeTerm{
			term:          t,
			env:           maps.Clone(p.Env),
			outliveParent: p.OutliveParent,
			noNotify:      p.NoNotify,
			cols:          cols,
			rows:          rows,
			screen:        []byte("prompt " + addr + "\r\n"),
		}
		fs.order = append(fs.order, addr)
		exit := fs.exitNext
		fs.exitNext = false
		fs.mu.Unlock()
		fs.emitEvent("terminal.created", addr)
		if exit {
			fs.ExitTerminal(addr, 0, "")
		}
		sendOK(RunResult{Address: addr, ID: id, CWD: cwd})

	case "terminal.kill":
		var p struct {
			Terminal string `json:"terminal"`
		}
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		fs.mu.Unlock()
		if ft == nil {
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		fs.ExitTerminal(p.Terminal, 0, "SIGTERM")
		sendOK(map[string]any{"stopped": true})

	case "terminal.rm":
		var p struct {
			Terminal string `json:"terminal"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			sendErr(-32602, "invalid_params", err.Error())
			return
		}
		if strings.TrimSpace(p.Terminal) == "" {
			sendErr(-32602, "invalid_params", "terminal is required")
			return
		}
		fs.mu.Lock()
		addr := p.Terminal
		ft := fs.terms[addr]
		if ft == nil {
			var matches []string
			for _, candidate := range fs.order {
				cft := fs.terms[candidate]
				if cft == nil || cft.term.Name == "" {
					continue
				}
				m := cft.term.MachineName()
				if (m == "" && cft.term.Name == p.Terminal) || (m != "" && m+"/"+cft.term.Name == p.Terminal) {
					matches = append(matches, candidate)
				}
			}
			if len(matches) > 1 {
				fs.mu.Unlock()
				sendErr(-32000, "ambiguous", "ambiguous terminal name: "+p.Terminal)
				return
			}
			if len(matches) == 1 {
				addr = matches[0]
				ft = fs.terms[addr]
			}
		}
		if ft == nil {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		if ft.term.State != "finished" {
			fs.mu.Unlock()
			sendErr(-32000, "running", addr+" is still running")
			return
		}
		delete(fs.terms, addr)
		fs.order = slices.DeleteFunc(fs.order, func(s string) bool { return s == addr })
		fs.mu.Unlock()
		fs.emitEvent("terminal.removed", addr)
		sendOK(RemoveResult{Removed: addr})

	case "terminal.label":
		var p struct {
			Terminal string            `json:"terminal"`
			Labels   map[string]string `json:"labels"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			sendErr(-32602, "invalid_params", err.Error())
			return
		}
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		if ft == nil {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		if ft.term.Labels == nil {
			ft.term.Labels = Labels{}
		}
		for k, v := range p.Labels {
			if k == "" {
				continue
			}
			if v == "" {
				delete(ft.term.Labels, k)
			} else {
				ft.term.Labels[k] = v
			}
		}
		fs.mu.Unlock()
		fs.emitEvent("terminal.updated", p.Terminal)
		sendOK(map[string]any{})

	case "terminal.read":
		var p ReadParams
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		if ft == nil {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		var b strings.Builder
		if p.Lines > 0 && len(ft.history) > 0 {
			start := max(0, len(ft.history)-p.Lines)
			for _, line := range ft.history[start:] {
				b.WriteString(line)
				b.WriteString("\n")
			}
		}
		b.Write(ft.screen)
		fs.mu.Unlock()
		sendOK(ReadResult{Text: b.String(), How: "screen"})

	case "terminal.put":
		var p PutParams
		_ = json.Unmarshal(req.Params, &p)
		raw, err := base64.StdEncoding.DecodeString(p.Data)
		if err != nil {
			sendErr(-32602, "invalid_params", "data is not base64")
			return
		}
		if len(raw) > maxPutBytes {
			sendErr(-32602, "invalid_params", "too large")
			return
		}
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		if ft == nil || ft.term.State != "live" {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		fs.puts[p.Terminal+":"+p.Name] = raw
		machine := ft.term.MachineName()
		localID := ft.term.LocalID()
		fs.mu.Unlock()
		base := "/tmp/hc-put/" + localID
		if machine != "" {
			base = "/remote/" + machine + "/hc-put/" + localID
		}
		sendOK(PutResult{Path: base + "/" + p.Name})

	case "terminal.attach":
		var rawMap map[string]json.RawMessage
		_ = json.Unmarshal(req.Params, &rawMap)
		if _, hasCols := rawMap["cols"]; !hasCols {
			sendErr(-32602, "invalid_params", "missing field `cols`")
			return
		}
		if _, hasRows := rawMap["rows"]; !hasRows {
			sendErr(-32602, "invalid_params", "missing field `rows`")
			return
		}
		var p AttachParams
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		ft := fs.terms[p.Terminal]
		if ft == nil || ft.term.State != "live" {
			fs.mu.Unlock()
			sendErr(-32003, "not_found", "terminal not found: "+p.Terminal)
			return
		}
		ch := fs.nextCh
		fs.nextCh++
		if !p.Observe && p.Cols > 0 && p.Rows > 0 {
			ft.cols, ft.rows = p.Cols, p.Rows
			ft.resizes = append(ft.resizes, [2]uint16{ft.cols, ft.rows})
		}
		v := &fakeViewer{
			conn:         fc,
			ch:           ch,
			observe:      p.Observe,
			resizeNotify: p.ResizeNotifications,
		}
		ft.viewers = append(ft.viewers, v)
		var paint bytes.Buffer
		if p.History > 0 && len(ft.history) > 0 {
			start := max(0, len(ft.history)-int(p.History))
			for _, line := range ft.history[start:] {
				paint.WriteString(line)
				paint.WriteString("\r\n")
			}
		}
		paint.Write(ft.screen)
		early := fs.EarlyPaintBeforeReply
		cols, rows := ft.cols, ft.rows
		fs.mu.Unlock()

		sendPaint := func() {
			if p.ResizeNotifications {
				_ = fc.send(Frame{Channel: ch, Kind: KindResize, Payload: EncodeResize(cols, rows)})
			}
			_ = fc.send(Frame{Channel: ch, Kind: KindData, Payload: paint.Bytes()})
		}
		if early {
			sendPaint()
			sendOK(AttachResult{Channel: ch, ResizeNotifications: p.ResizeNotifications, AutomaticInput: true})
		} else {
			sendOK(AttachResult{Channel: ch, ResizeNotifications: p.ResizeNotifications, AutomaticInput: true})
			sendPaint()
		}

	case "events.subscribe":
		fs.mu.Lock()
		ch := fs.nextCh
		fs.nextCh++
		fs.subs = append(fs.subs, &fakeEventSub{conn: fc, ch: ch})
		seq := fs.seq
		var terms []Terminal
		for _, addr := range fs.order {
			if ft := fs.terms[addr]; ft != nil && ft.term.State == "live" {
				t := ft.term
				t.Labels = t.Labels.Clone()
				terms = append(terms, t)
			}
		}
		fs.mu.Unlock()
		sendOK(SubscribeResult{Seq: seq, Terminals: terms, Channel: ch})

	case "doc.get":
		var p DocGetParams
		_ = json.Unmarshal(req.Params, &p)
		fs.mu.Lock()
		d := fs.docs[p.On+"\x00"+p.Name]
		fs.mu.Unlock()
		if d == nil {
			sendOK(DocGetResult{Version: 0, Value: json.RawMessage("null")})
			return
		}
		sendOK(DocGetResult{Version: d.version, Value: d.value})

	case "doc.set":
		var p struct {
			Name    string          `json:"name"`
			On      string          `json:"on"`
			Version uint64          `json:"version"`
			Value   json.RawMessage `json:"value"`
		}
		_ = json.Unmarshal(req.Params, &p)
		key := p.On + "\x00" + p.Name
		fs.mu.Lock()
		d := fs.docs[key]
		if d == nil {
			d = &fakeDoc{}
			fs.docs[key] = d
		}
		if p.Version != d.version {
			fs.mu.Unlock()
			sendErr(-32009, "conflict", "version mismatch")
			return
		}
		d.version++
		d.value = bytes.Clone(p.Value)
		v := d.version
		fs.mu.Unlock()
		sendOK(DocSetResult{Version: v})

	default:
		sendErr(-32601, "method_not_found", "unknown method: "+req.Method)
	}
}

func (fs *FakeServer) machinesLocked() []Machine {
	out := make([]Machine, 0, len(fs.machines))
	for _, m := range fs.machines {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (fs *FakeServer) emitEvent(typ, target string) {
	fs.mu.Lock()
	fs.seq++
	seq := fs.seq
	subs := slices.Clone(fs.subs)
	fs.mu.Unlock()
	line, _ := json.Marshal(Event{Seq: seq, Type: typ, Terminal: target})
	line = append(line, '\n')
	for _, s := range subs {
		_ = s.conn.send(Frame{Channel: s.ch, Kind: KindData, Payload: line})
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// DrainUntil waits until pred returns true or timeout expires; helper for tests.
func DrainUntil(timeout time.Duration, pred func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return pred()
}

var _ = io.EOF

type cappedBuffer struct {
	limit     int
	buf       []byte
	truncated bool
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
	rem := w.limit - len(w.buf)
	if rem > 0 {
		n := min(rem, len(p))
		w.buf = append(w.buf, p[:n]...)
		if n < len(p) {
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (fs *FakeServer) handleExec(raw json.RawMessage, sendOK func(any), sendErr func(int, string, string)) {
	var p ExecParams
	if err := json.Unmarshal(raw, &p); err != nil {
		sendErr(-32602, "invalid_params", err.Error())
		return
	}
	if p.On != "" {
		fs.mu.Lock()
		_, ok := fs.machines[p.On]
		fs.mu.Unlock()
		if !ok {
			sendErr(-32004, "machine_unknown", "unknown machine: "+p.On)
			return
		}
	}
	if len(p.Argv) == 0 && p.Line == "" {
		sendErr(-32602, "invalid_params", "missing argv or line")
		return
	}
	if len(p.Argv) > 0 && p.Line != "" {
		sendErr(-32602, "invalid_params", "cannot specify both argv and line")
		return
	}
	if p.Timeout < 0 {
		sendErr(-32602, "invalid_params", "timeout must not be negative")
		return
	}
	var stdinBytes []byte
	if p.Input != "" {
		var err error
		stdinBytes, err = base64.StdEncoding.DecodeString(p.Input)
		if err != nil {
			sendErr(-32602, "invalid_params", "input is not base64")
			return
		}
		if len(stdinBytes) > maxPutBytes {
			sendErr(-32602, "invalid_params", "input too large")
			return
		}
	}
	timeout := 60 * time.Second
	if p.Timeout > 0 {
		sec := min(p.Timeout, 600.0)
		timeout = time.Duration(sec * float64(time.Second))
		if timeout <= 0 {
			timeout = time.Millisecond
		}
	}
	ctx, cancel := context.WithTimeout(fs.ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if len(p.Argv) > 0 {
		cmd = exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", p.Line)
	}
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}
	cmd.WaitDelay = 200 * time.Millisecond
	if p.CWD != "" {
		cmd.Dir = p.CWD
	}
	if len(p.Env) > 0 {
		env := os.Environ()
		for k, v := range p.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	if len(stdinBytes) > 0 {
		cmd.Stdin = bytes.NewReader(stdinBytes)
	}
	stdoutBuf := &cappedBuffer{limit: maxFakeExecStdout}
	stderrBuf := &cappedBuffer{limit: maxFakeExecStderr}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	err := cmd.Run()
	ms := uint64(time.Since(start).Milliseconds())

	if fs.ctx.Err() != nil {
		return
	}
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err != nil && !timedOut {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			sendErr(-32000, "spawn_failed", err.Error())
			return
		}
	}
	var code *int
	var signal *int
	if cmd.ProcessState != nil {
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			s := int(ws.Signal())
			signal = &s
		} else {
			c := cmd.ProcessState.ExitCode()
			code = &c
		}
	} else if !timedOut {
		c := 0
		code = &c
	}
	sendOK(map[string]any{
		"stdout":    base64.StdEncoding.EncodeToString(stdoutBuf.buf),
		"stderr":    base64.StdEncoding.EncodeToString(stderrBuf.buf),
		"code":      code,
		"signal":    signal,
		"truncated": stdoutBuf.truncated || stderrBuf.truncated,
		"timed_out": timedOut,
		"ms":        ms,
	})
}
