package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// seen is an event the client received: a global event, or a session event
// named by its own type ("block_event/<name>" for block events).
type seen struct {
	name    string
	payload json.RawMessage
}

type collector struct {
	mu   sync.Mutex
	list []seen
}

func (c *collector) run(conn *client.Conn) {
	for e := range conn.Events() {
		s := seen{name: e.Type, payload: e.Payload}
		if e.Type == "session_event" {
			var se rex.SessionEvent
			if json.Unmarshal(e.Payload, &se) == nil {
				s = seen{name: se.Event.Type, payload: se.Event.Payload}
				if se.Event.Type == "block_event" {
					var be struct {
						Name    string          `json:"name"`
						Payload json.RawMessage `json:"payload"`
					}
					if json.Unmarshal(se.Event.Payload, &be) == nil {
						s = seen{name: "block_event/" + be.Name, payload: be.Payload}
					}
				}
			}
		}
		c.mu.Lock()
		c.list = append(c.list, s)
		c.mu.Unlock()
	}
}

func (c *collector) count(name, contains string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.list {
		if s.name == name && strings.Contains(string(s.payload), contains) {
			n++
		}
	}
	return n
}

func (c *collector) wait(t *testing.T, name string, contains string) seen {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, s := range c.list {
			if s.name == name && strings.Contains(string(s.payload), contains) {
				c.mu.Unlock()
				return s
			}
		}
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, len(c.list))
	for i, s := range c.list {
		names[i] = s.name
	}
	t.Fatalf("no %s event containing %q; saw %v", name, contains, names)
	return seen{}
}

type fixture struct {
	b    *Backend
	conn *client.Conn
	ev   *collector
	ctx  context.Context
}

func newFixture(t *testing.T, d tmuxctl.Driver, serverID string) *fixture {
	t.Helper()
	b := New(d, serverID)
	srv := server.New()
	if err := backend.Register(srv, b); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	conn, err := client.Dial(t.Context(), hs.URL, &client.Options{Kind: "app", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ev := &collector{}
	go ev.run(conn)
	t.Cleanup(func() {
		conn.Close()
		hs.Close()
		b.Close()
	})
	return &fixture{b: b, conn: conn, ev: ev, ctx: t.Context()}
}

func (f *fixture) call(t *testing.T, method string, payload, out any) error {
	t.Helper()
	return f.conn.Call(f.ctx, method, payload, out)
}

func (f *fixture) must(t *testing.T, method string, payload, out any) {
	t.Helper()
	if err := f.call(t, method, payload, out); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

func codeOf(err error) string {
	var re *rex.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func (f *fixture) view(t *testing.T, sid string) backend.View {
	t.Helper()
	var v backend.View
	f.must(t, "session.view", map[string]any{"session_id": sid}, &v)
	return v
}

// blocksOf lists the block ids of a view in layer order.
func blocksOf(v backend.View) []string {
	var out []string
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				out = append(out, *b.BlockID)
			}
		}
	}
	return out
}

func block(label string) map[string]any {
	return map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "label": label}}
}

// readUntil reads a terminal stream until the output holds want.
func readUntil(t *testing.T, s *client.Stream, want string) (out string, msgs []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var buf bytes.Buffer
	for !strings.Contains(buf.String(), want) {
		parts, err := s.Read(ctx)
		if err != nil {
			t.Fatalf("reading the stream for %q: %v (got %q)", want, err, buf.String())
		}
		for _, p := range parts {
			if p.Type != "" {
				msgs = append(msgs, p.Type)
				continue
			}
			buf.Write(p.Output)
		}
	}
	return buf.String(), msgs
}

// transcript reads a terminal stream until its output ends with want, and
// returns the output with each size message as <resize COLSxROWS>.
func transcript(t *testing.T, s *client.Stream, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var buf strings.Builder
	for !strings.HasSuffix(buf.String(), want) {
		parts, err := s.Read(ctx)
		if err != nil {
			t.Fatalf("reading the stream for %q: %v (got %q)", want, err, buf.String())
		}
		for _, p := range parts {
			switch p.Type {
			case "":
				buf.Write(p.Output)
			case "resize":
				var m struct{ Cols, Rows int }
				json.Unmarshal(p.Message, &m)
				fmt.Fprintf(&buf, "<resize %dx%d>", m.Cols, m.Rows)
			}
		}
	}
	return buf.String()
}

// streamReady reads a terminal stream up to its size message, which the
// server sends once it is subscribed to the pane's output: what the pane
// writes from then on reaches the stream live.
func streamReady(t *testing.T, s *client.Stream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		parts, err := s.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for the stream to start: %v", err)
		}
		for _, p := range parts {
			if p.Type == "resize" {
				return
			}
		}
	}
}

func TestFakeTmux(t *testing.T) {
	fake := tmuxctl.NewFakeServer()
	main, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "main", CWD: "/tmp", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, fake, "fake")

	var st backend.ServerStatusResult
	f.must(t, "server.status", nil, &st)
	if st.SessionCount != 1 || backend.Val(st.HostID) != f.b.IDs.HostID || st.PID == 0 {
		t.Fatalf("server.status = %+v", st)
	}
	var km backend.ClientKeymapResult
	f.must(t, "client.keymap", map[string]any{}, &km)
	if km.Config.InstanceID != st.InstanceID || km.Config.Generation != st.Config.Generation {
		t.Fatalf("status %q gen %d; keymap %q gen %d", st.InstanceID, st.Config.Generation, km.Config.InstanceID, km.Config.Generation)
	}
	var reload backend.ServerConfigReloadResult
	f.must(t, "server.config_reload", nil, &reload)
	var st2 backend.ServerStatusResult
	f.must(t, "server.status", nil, &st2)
	if st2.Config.Generation != st.Config.Generation+1 || st2.Config.Generation != reload.Generation {
		t.Errorf("generation after reload = %d; want %d", st2.Config.Generation, st.Config.Generation+1)
	}
	var ver backend.ServerVersionResult
	f.must(t, "server.version", nil, &ver)
	if ver.RexVersion != Version {
		t.Fatalf("server.version = %+v; Common should answer with %q", ver, Version)
	}

	var list backend.SessionListResult
	f.must(t, "session.list", nil, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].Label != "main" {
		t.Fatalf("session.list = %+v", list)
	}
	sid := list.Sessions[0].SessionID

	if err := f.call(t, "session.view", map[string]any{"session_id": "session:nope"}, nil); codeOf(err) != rex.CodeSessionNotFound {
		t.Errorf("session.view of an unknown session: %v", err)
	}
	var att backend.SessionAttachResult
	f.must(t, "session.attach", map[string]any{"session_id": sid}, &att)
	if att.ClientID == "" || len(att.View.Windows) != 1 {
		t.Fatalf("session.attach = %+v", att)
	}
	w0 := att.View.Windows[0]
	if len(w0.Layers) != 1 || w0.Layers[0].Kind != "tiled" || len(w0.Layers[0].Blocks) != 1 {
		t.Fatalf("window = %+v", w0)
	}
	bid := *w0.Layers[0].Blocks[0].BlockID
	if w0.Layers[0].Blocks[0].Owner != nil || backend.Val(w0.FocusedBlockID) != bid {
		t.Fatalf("block = %+v, focused %v", w0.Layers[0].Blocks[0], w0.FocusedBlockID)
	}

	// The terminal stream: the snapshot, the size, then live output.
	stream, err := f.conn.Terminal(f.ctx, sid, bid)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	streamReady(t, stream)
	fake.WriteOutput(main.PaneID, []byte("hello \x1b]52;c;Y2xpcA==\x07world"))
	readUntil(t, stream, "world")
	clip := f.ev.wait(t, "block_event/clipboard_written", "clip")
	if !strings.Contains(string(clip.payload), `"text":"clip"`) {
		t.Errorf("clipboard_written = %s", clip.payload)
	}

	// Input.
	var wr backend.TerminalWriteResult
	f.must(t, "com.superlogical.terminal.write", map[string]any{"session_id": sid, "block_id": bid, "data": "ls\r"}, &wr)
	if wr.BytesWritten != 3 || string(fake.Input(main.PaneID)) != "ls\r" {
		t.Errorf("write: %+v, input %q", wr, fake.Input(main.PaneID))
	}
	f.must(t, "block.event", map[string]any{"session_id": sid, "block_id": bid, "event": map[string]any{"type": "key", "payload": map[string]any{"key": "a", "text": "a"}}}, nil)
	f.must(t, "block.event", map[string]any{"session_id": sid, "block_id": bid, "event": map[string]any{"type": "paste", "payload": map[string]any{"text": "xy\x1b[31m"}}}, nil)
	var ck backend.ClientKeyResult
	f.must(t, "client.key", map[string]any{"session_id": sid, "prefix": []string{"ctrl+b"}, "key": map[string]any{"key": "c", "text": "c", "action": "press"}}, &ck)
	if got := string(fake.Input(main.PaneID)); got != "ls\raxy[31m\x02c" {
		t.Errorf("input = %q", got)
	}
	// Common pastes uploaded paths as a bracketed paste; the pane gets the
	// markers only when its program turned bracketed paste on.
	f.must(t, "com.superlogical.terminal.write", map[string]any{"session_id": sid, "block_id": bid, "data": "\x1b[200~/tmp/a.txt\x1b[201~"}, &wr)
	if got := string(fake.Input(main.PaneID)); !strings.HasSuffix(got, "c/tmp/a.txt") {
		t.Errorf("paste with bracketed paste off: input = %q", got)
	}
	fake.WriteOutput(main.PaneID, []byte("\x1b[?2004h"))
	f.must(t, "com.superlogical.terminal.write", map[string]any{"session_id": sid, "block_id": bid, "data": "\x1b[200~/tmp/b.txt\x1b[201~"}, &wr)
	if got := string(fake.Input(main.PaneID)); !strings.HasSuffix(got, "/tmp/a.txt\x1b[200~/tmp/b.txt\x1b[201~") {
		t.Errorf("paste with bracketed paste on: input = %q", got)
	}
	fake.WriteOutput(main.PaneID, []byte("\x1b[?2004l"))
	var ld backend.TerminalListDirResult
	f.must(t, "com.superlogical.terminal.list_dir", map[string]any{"session_id": sid, "block_id": bid, "path": "."}, &ld)
	if ld.Path != "/tmp" || ld.Status != "ok" {
		t.Errorf("list_dir = %+v; relative paths should start at the pane's directory", ld)
	}
	if err := f.call(t, "block.event", map[string]any{"session_id": sid, "block_id": bid, "event": map[string]any{"type": "nope"}}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Errorf("unknown block event: %v", err)
	}

	// Windows and splits.
	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{"session_id": sid, "window_label": "second", "layout": block("b2")}, &nw)
	if nw.WindowID == nil || len(nw.BlockIDs) != 1 {
		t.Fatalf("new_window = %+v", nw)
	}
	f.ev.wait(t, "window_created", "second")
	f.ev.wait(t, "block_owner_changed", nw.BlockIDs[0])
	if nv := f.view(t, sid); backend.Val(nv.Windows[1].Layers[0].Blocks[0].Owner) != att.ClientID {
		t.Errorf("a block the client created is not its own: %+v", nv.Windows[1].Layers[0].Blocks[0])
	}
	v := f.view(t, sid)
	if len(v.Windows) != 2 || backend.Val(v.Windows[1].Label) != "second" || backend.Val(v.ActiveWindowID) != *nw.WindowID {
		t.Fatalf("view after new_window = %+v", v)
	}
	var ns backend.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{"session_id": sid, "anchor_id": nw.BlockIDs[0], "direction": "horizontal", "side": "after", "layout": block("b3")}, &ns)
	if len(ns.BlockIDs) != 1 || len(ns.SplitIDs) != 1 {
		t.Fatalf("new_split = %+v", ns)
	}
	f.ev.wait(t, "block_created", ns.BlockIDs[0])
	if own := f.ev.wait(t, "block_owner_changed", ns.BlockIDs[0]); !strings.Contains(string(own.payload), `"reason":"create"`) {
		t.Errorf("owner event = %s", own.payload)
	}
	v = f.view(t, sid)
	if l := v.Windows[1].Layers[0]; len(l.Blocks) != 2 || l.Layout.Split == nil || l.Layout.Split.Direction != "horizontal" {
		t.Fatalf("split layout = %+v", l.Layout)
	}
	var rev backend.SessionCloseLayerResult
	f.must(t, "session.set_window_label", map[string]any{"session_id": sid, "window_id": *nw.WindowID, "label": "renamed"}, &rev)
	f.must(t, "session.set_block_label", map[string]any{"session_id": sid, "block_id": ns.BlockIDs[0], "label": "lbl"}, &rev)
	f.must(t, "session.set_label", map[string]any{"session_id": sid, "label": "Main Work"}, &rev)
	f.ev.wait(t, "session_label_changed", "Main Work")
	v = f.view(t, sid)
	if backend.Val(v.Label) != "Main Work" || backend.Val(v.Windows[1].Label) != "renamed" || backend.Val(v.Windows[1].Layers[0].Blocks[1].Label) != "lbl" {
		t.Errorf("labels = %v %v %v", backend.Val(v.Label), backend.Val(v.Windows[1].Label), v.Windows[1].Layers[0].Blocks[1].Label)
	}

	// Focus, with the history Common keeps.
	f.must(t, "session.focus_window", map[string]any{"session_id": sid, "window_id": *v.Windows[0].WindowID}, &rev)
	f.must(t, "session.focus_block", map[string]any{"session_id": sid, "block_id": ns.BlockIDs[0]}, &rev)
	if v = f.view(t, sid); backend.Val(v.ActiveWindowID) != *nw.WindowID || backend.Val(v.Windows[1].FocusedBlockID) != ns.BlockIDs[0] {
		t.Errorf("focus_block did not activate the block's window: %+v", v)
	}
	f.must(t, "session.focus_previous_pane", map[string]any{"session_id": sid, "wrap": true}, &rev)
	f.must(t, "session.focus_direction", map[string]any{"session_id": sid, "direction": "right"}, &rev)
	f.must(t, "session.focus_next_window", map[string]any{"session_id": sid, "wrap": true}, &rev)
	var back backend.FocusHistoryReverseResult
	f.must(t, "focus_history.reverse", map[string]any{}, &back)
	if !back.Reversed {
		t.Errorf("focus_history.reverse = %+v", back)
	}

	// Ownership and sizes are Common's, over this backend's Sizer.
	var own backend.SessionOwnBlockResult
	f.must(t, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{bid}}, &own)
	if len(own.Blocks) != 1 || backend.Val(own.Blocks[0].Owner) != att.ClientID {
		t.Fatalf("own_block = %+v", own)
	}
	f.ev.wait(t, "block_owner_changed", att.ClientID)
	if v = f.view(t, sid); backend.Val(v.Windows[0].Layers[0].Blocks[0].Owner) != att.ClientID {
		t.Errorf("view does not show the owner: %+v", v.Windows[0].Layers[0].Blocks[0])
	}
	fake.WriteOutput(main.PaneID, []byte("small"))
	f.must(t, "com.superlogical.terminal.resize", map[string]any{"session_id": sid, "block_id": bid, "columns": 101, "rows": 31}, nil)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, r := fake.WindowSize(main.WindowID); c == 101 && r == 31 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("window size = %dx%d; want 101x31", c, r)
		}
	}
	fake.WriteOutput(main.PaneID, []byte("big"))
	// The stream's size changes between the output written before and after.
	if got := transcript(t, stream, "big"); !strings.HasSuffix(got, `small<resize 101x31>big`) {
		t.Errorf("stream = %q", got)
	}
	f.ev.wait(t, "block_event/size_changed", `"columns":101`)
	if n := f.ev.count("block_event/size_changed", `"columns":101`); n != 1 {
		t.Errorf("%d size_changed events for one resize", n)
	}
	var sz backend.TerminalSizeResult
	f.must(t, "com.superlogical.terminal.size", map[string]any{"session_id": sid, "block_id": bid}, &sz)
	if sz.Columns != 101 || sz.Rows != 31 || backend.Val(sz.Owner) != att.ClientID {
		t.Errorf("terminal.size = %+v", sz)
	}
	f.must(t, "session.disown_block", map[string]any{"session_id": sid, "block_ids": []string{bid}}, nil)

	// Text, titles and processes.
	fake.SetPaneTitle(main.PaneID, "my title")
	var title backend.TerminalTitleResult
	f.must(t, "com.superlogical.terminal.title", map[string]any{"session_id": sid, "block_id": bid}, &title)
	if title.Title != "my title" {
		t.Errorf("title = %+v", title)
	}
	var pwd backend.TerminalPwdResult
	f.must(t, "com.superlogical.terminal.pwd", map[string]any{"session_id": sid, "block_id": bid}, &pwd)
	if !strings.HasSuffix(backend.Val(pwd.Pwd), "/tmp") {
		t.Errorf("pwd = %+v", pwd)
	}
	var proc backend.TerminalProcessResult
	f.must(t, "com.superlogical.terminal.process", map[string]any{"session_id": sid, "block_id": bid}, &proc)
	var fm backend.TerminalFormatResult
	f.must(t, "com.superlogical.terminal.format", map[string]any{"session_id": sid, "block_id": bid, "format": "text"}, &fm)
	if !strings.Contains(fm.Content, "hello") || strings.Contains(fm.Content, "\x1b") {
		t.Errorf("format text = %q", fm.Content)
	}
	f.must(t, "com.superlogical.terminal.format", map[string]any{"session_id": sid, "block_id": bid, "format": "html"}, &fm)
	if !strings.HasPrefix(fm.Content, "<pre>") {
		t.Errorf("format html = %q", fm.Content)
	}
	f.must(t, "com.superlogical.terminal.format", map[string]any{"session_id": sid, "block_id": bid, "max_bytes": 4}, &fm)
	if fm.ID == nil || backend.Val(fm.Eof) || len(fm.Content) > 4 {
		t.Fatalf("paged format = %+v", fm)
	}
	var rd backend.TerminalBlobReadResult
	f.must(t, "com.superlogical.terminal.blob_read", map[string]any{"session_id": sid, "block_id": bid, "id": *fm.ID, "offset": 4}, &rd)
	if !strings.Contains(rd.Data, "o ") || !rd.Eof {
		t.Errorf("blob_read = %+v", rd)
	}
	for _, m := range []string{"modes", "input_mode"} {
		if err := f.call(t, "com.superlogical.terminal."+m, map[string]any{"session_id": sid, "block_id": bid}, nil); codeOf(err) != rex.CodeNotSupported {
			t.Errorf("%s: %v", m, err)
		}
	}
	f.must(t, "com.superlogical.terminal.set_theme", map[string]any{"session_id": sid, "block_id": bid, "background": "#102030"}, nil)
	f.must(t, "com.superlogical.terminal.clear", map[string]any{"session_id": sid, "block_id": bid}, nil)
	if fake.ClearedHistory(main.PaneID) != 1 {
		t.Errorf("history was not cleared")
	}

	// Blocks, layers and targets.
	var lb backend.SessionListBlocksResult
	f.must(t, "session.list_blocks", map[string]any{"session_id": sid}, &lb)
	if len(lb.Blocks) != 3 {
		t.Errorf("list_blocks = %+v", lb)
	}
	var db backend.SessionDescribeBlockResult
	f.must(t, "session.describe_block", map[string]any{"session_id": sid, "block_id": bid}, &db)
	if db.Block.Placement != "placed" || db.API == nil {
		t.Errorf("describe_block = %+v", db.Block)
	}
	var cr backend.BlockCreatorListResult
	f.must(t, "block_creator.list", nil, &cr)
	// The terminal, then the viewer: tmux makes viewers on this machine.
	if len(cr.Creators) != 2 || cr.Creators[0].Name != rex.TerminalCreator || cr.Creators[1].Name != rex.ViewerCreator {
		t.Errorf("block_creator.list = %+v", cr)
	}
	if err := f.call(t, "session.new_block", map[string]any{"session_id": sid, "flavor": "nope"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Errorf("new_block with a bad flavor: %v", err)
	}
	if err := f.call(t, "session.new_block", map[string]any{"session_id": sid, "flavor": rex.ShellFlavor}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Errorf("new_block: %v", err)
	}
	if err := f.call(t, "session.detach_block", map[string]any{"session_id": sid, "block_id": bid}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Errorf("detach_block: %v", err)
	}

	var fb backend.SessionFloatBlockResult
	f.must(t, "session.float_block", map[string]any{"session_id": sid, "block_id": ns.BlockIDs[0], "bounds": []float64{0.1, 0.1, 0.5, 0.5}}, &fb)
	v = f.view(t, sid)
	if len(v.Windows[1].Layers) != 2 || v.Windows[1].Layers[1].Kind != "floating" || backend.Val(v.Windows[1].Layers[1].LayerID) != *fb.LayerID {
		t.Fatalf("after float_block: %+v", v.Windows[1].Layers)
	}
	var nl backend.SessionNewLayerResult
	f.must(t, "session.new_layer", map[string]any{"session_id": sid, "window_id": *nw.WindowID, "bounds": []float64{0, 0, 0.4, 0.4}, "layout": block("lay")}, &nl)
	if v = f.view(t, sid); backend.Val(v.Windows[1].Layers[2].Blocks[0].Owner) != att.ClientID {
		t.Errorf("a layer block the client created is not its own: %+v", v.Windows[1].Layers[2].Blocks[0])
	}
	f.must(t, "session.set_layer_state", map[string]any{"session_id": sid, "layer_id": *nl.LayerID, "state": "minimized"}, &rev)
	if v = f.view(t, sid); backend.Val(v.Windows[1].Layers[2].State) != "minimized" {
		t.Errorf("layer state = %+v", v.Windows[1].Layers[2])
	}
	f.must(t, "session.set_layer_state", map[string]any{"session_id": sid, "layer_id": *nl.LayerID, "state": "normal", "focus": true}, &rev)
	f.must(t, "session.raise_layer", map[string]any{"session_id": sid, "layer_id": *fb.LayerID}, &rev)
	f.must(t, "session.lower_layer", map[string]any{"session_id": sid, "layer_id": *fb.LayerID}, &rev)
	f.must(t, "session.resize_layer", map[string]any{"session_id": sid, "layer_id": *fb.LayerID, "bounds": []float64{0, 0, 0.9, 0.9}}, &rev)
	f.must(t, "session.close_layer", map[string]any{"session_id": sid, "layer_id": *nl.LayerID}, &rev)

	var res backend.TargetResolveResult
	f.must(t, "target.resolve", map[string]any{"kinds": []string{"session"}, "queries": []string{"Main Work"}}, &res)
	if len(res.Results) != 1 || res.Results[0].Status != "resolved" || backend.Val(res.Results[0].Target.SessionID) != sid {
		t.Errorf("target.resolve = %+v", res)
	}
	var comp backend.TargetCompleteResult
	f.must(t, "target.complete", map[string]any{"kinds": []string{"window"}, "prefix": "re", "scope": map[string]any{"session": sid}}, &comp)
	if len(comp.Completions) != 1 || comp.Completions[0].Value != "renamed" {
		t.Errorf("target.complete = %+v", comp)
	}

	var cl backend.SessionListClientsResult
	f.must(t, "session.list_clients", map[string]any{"session_id": sid}, &cl)
	if len(cl.Clients) != 1 || backend.Val(cl.Clients[0].ClientID) != att.ClientID {
		t.Errorf("list_clients = %+v", cl)
	}

	// Rearranging.
	w2 := f.view(t, sid).Windows[1]
	f.must(t, "session.zoom_block", map[string]any{"session_id": sid, "block_id": *w2.Layers[0].Blocks[0].BlockID, "zoom": true}, nil)
	f.must(t, "session.zoom_block", map[string]any{"session_id": sid, "block_id": *w2.Layers[0].Blocks[0].BlockID, "zoom": false}, nil)
	f.must(t, "session.move_window", map[string]any{"session_id": sid, "window_id": *nw.WindowID, "before_window_id": *v.Windows[0].WindowID}, &rev)
	if v = f.view(t, sid); backend.Val(v.Windows[0].Label) != "renamed" {
		t.Errorf("move_window: %+v", v.Windows)
	}

	// Closing.
	f.must(t, "block.close", map[string]any{"session_id": sid, "block_id": ns.BlockIDs[0]}, nil)
	f.must(t, "session.close_window", map[string]any{"session_id": sid, "window_id": *nw.WindowID}, &rev)
	f.ev.wait(t, "window_closed", *nw.WindowID)
	if len(f.view(t, sid).Windows) != 1 {
		t.Errorf("window was not closed")
	}

	// A session another client makes shows up as events.
	other, err := fake.NewSession(t.Context(), tmuxctl.SpawnParams{SessionName: "other", Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	f.must(t, "session.attach_all", map[string]any{"event_scope": "all"}, nil)
	if err := f.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.ev.wait(t, "session_created", "other")
	var created backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{"label": "made", "initial_windows": []map[string]any{{"window_label": "w", "layout": block("x")}}}, &created)
	if len(created.InitialWindows) != 1 || len(created.InitialWindows[0].BlockIDs) != 1 {
		t.Fatalf("session.create = %+v", created)
	}
	f.ev.wait(t, "block_owner_changed", created.InitialWindows[0].BlockIDs[0])
	f.must(t, "session.destroy", map[string]any{"session_id": created.SessionID}, nil)
	f.ev.wait(t, "session_destroyed", created.SessionID)
	var boot backend.SessionBootstrapResult
	f.must(t, "session.bootstrap", map[string]any{"event_scope": "all", "preferred_session_id": sid, "data_tickets": []map[string]any{{"creator_name": rex.TerminalCreator, "data_ref_id": "terminal"}}}, &boot)
	if boot.SelectedSession == nil || boot.SelectedSession.Session.SessionID != sid || len(boot.DataTickets) == 0 || boot.ClientID == "" {
		t.Errorf("session.bootstrap = %+v", boot)
	}
	_ = other

	var stop error = f.call(t, "server.stop", map[string]any{"if_idle": true}, nil)
	if codeOf(stop) != rex.CodeConflict {
		t.Errorf("server.stop if_idle on a busy server: %v", stop)
	}
}

// TestRealTmux runs the backend against a tmux server of its own, on the
// socket herdrex-test-<random> with no configuration file; it never reaches
// the user's tmux.
func TestRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	srv, err := tmuxctl.StartIsolatedServer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	if !strings.HasPrefix(srv.Target.SocketName, "herdrex-test-") {
		t.Fatalf("test server target = %+v", srv.Target)
	}
	d := tmuxctl.NewCLIDriver(srv.Target)
	f := newFixture(t, d, srv.Target.Label())

	var created backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{"label": "e2e", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{
		"flavor": rex.ShellFlavor, "options": map[string]any{"cwd": "/tmp", "command": []string{"sh"}},
	}}}}}, &created)
	sid, bid := created.SessionID, created.InitialWindows[0].BlockIDs[0]
	var list backend.SessionListResult
	f.must(t, "session.list", nil, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].Label != "e2e" {
		t.Fatalf("session.list = %+v", list)
	}
	var att backend.SessionAttachResult
	f.must(t, "session.attach", map[string]any{"session_id": sid}, &att)
	if blocksOf(att.View)[0] != bid {
		t.Fatalf("view = %+v", att.View)
	}

	stream, err := f.conn.Terminal(f.ctx, sid, bid)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var wr backend.TerminalWriteResult
	f.must(t, "com.superlogical.terminal.write", map[string]any{"session_id": sid, "block_id": bid, "data": "echo e2e_ok_$((20+22))\r"}, &wr)
	readUntil(t, stream, "e2e_ok_42")

	deadline := time.Now().Add(5 * time.Second)
	var fm backend.TerminalFormatResult
	for time.Now().Before(deadline) {
		f.must(t, "com.superlogical.terminal.format", map[string]any{"session_id": sid, "block_id": bid}, &fm)
		if strings.Contains(fm.Content, "e2e_ok_42") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(fm.Content, "e2e_ok_42") {
		t.Errorf("format = %q", fm.Content)
	}
	var pwd backend.TerminalPwdResult
	f.must(t, "com.superlogical.terminal.pwd", map[string]any{"session_id": sid, "block_id": bid}, &pwd)
	if !strings.Contains(backend.Val(pwd.Pwd), "tmp") {
		t.Errorf("pwd = %+v", pwd)
	}

	f.must(t, "session.own_block", map[string]any{"session_id": sid}, nil)
	f.must(t, "com.superlogical.terminal.resize", map[string]any{"session_id": sid, "block_id": bid, "columns": 91, "rows": 27}, nil)
	var sz backend.TerminalSizeResult
	f.must(t, "com.superlogical.terminal.size", map[string]any{"session_id": sid, "block_id": bid}, &sz)
	if sz.Columns != 91 || sz.Rows != 27 {
		t.Errorf("size = %+v; want 91x27", sz)
	}
	f.ev.wait(t, "block_event/size_changed", `"columns":91`)

	var nw backend.SessionNewWindowResult
	f.must(t, "session.new_window", map[string]any{"session_id": sid, "window_label": "two"}, &nw)
	var ns backend.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{"session_id": sid, "anchor_id": nw.BlockIDs[0], "direction": "vertical", "side": "after", "layout": block("s")}, &ns)
	if v := f.view(t, sid); len(v.Windows) != 2 || len(v.Windows[1].Layers[0].Blocks) != 2 {
		t.Errorf("view = %+v", v.Windows)
	}

	f.must(t, "session.destroy", map[string]any{"session_id": sid}, nil)
	f.ev.wait(t, "session_destroyed", sid)
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Ping(context.Background()); err == nil {
		t.Error("the test tmux server is still running")
	}
}
