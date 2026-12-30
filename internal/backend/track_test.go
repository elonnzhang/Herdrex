package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// trackRig sends a Tracker's events through a Rex server to a client
// attached to every session, and reads them back.
type trackRig struct {
	srv   *server.Server
	conn  *rexcli.Conn
	marks int
}

func newTrackRig(t *testing.T) *trackRig {
	t.Helper()
	srv := server.New()
	srv.Handle("session.attach_all", func(_ context.Context, c *server.Client, _ json.RawMessage) (any, error) {
		return map[string]any{}, srv.AttachAll(c, "all")
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	c, err := rexcli.Dial(t.Context(), ts.URL, &rexcli.Options{Kind: "cli", Name: "tracktest"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Call(t.Context(), "session.attach_all", map[string]any{"event_scope": "all"}, nil); err != nil {
		t.Fatal(err)
	}
	r := &trackRig{srv: srv, conn: c}
	r.send(t, nil)
	return r
}

// sentEvent is one session event as a client reads it: a block event by its
// name and payload, any other by its type and payload.
type sentEvent struct {
	Session, Type, Block string
	Payload              json.RawMessage
}

// send sends es and returns the session events a client reads for them.
func (r *trackRig) send(t *testing.T, es Events) []sentEvent {
	t.Helper()
	es.Send(r.srv)
	r.marks++
	r.srv.SessionEvent("session:mark", "mark", map[string]int{"n": r.marks})
	var out []sentEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-r.conn.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if err := json.Unmarshal(ev.Payload, &se); err != nil {
				t.Fatal(err)
			}
			switch se.Event.Type {
			case "mark":
				var m struct{ N int }
				_ = json.Unmarshal(se.Event.Payload, &m)
				if m.N == r.marks {
					return out
				}
				continue
			case "block_event":
				var be rex.BlockEvent
				if err := json.Unmarshal(se.Event.Payload, &be); err != nil {
					t.Fatal(err)
				}
				out = append(out, sentEvent{se.SessionID, be.Name, be.BlockID, be.Payload})
				continue
			}
			out = append(out, sentEvent{Session: se.SessionID, Type: se.Event.Type, Payload: se.Event.Payload})
		case <-timeout:
			t.Fatalf("mark %d never arrived", r.marks)
		}
	}
}

// named is the payloads of the events in evs of type or block event name,
// as JSON.
func named(evs []sentEvent, name string) []string {
	var out []string
	for _, e := range evs {
		if e.Type == name {
			out = append(out, string(e.Payload))
		}
	}
	return out
}

func noExit(string) (*ChildExited, bool) { return nil, false }

func shellAt(pid int64, cwd string) *Child {
	return &Child{PID: pid, UserID: 501, Name: "zsh", Argv0: Ptr("-zsh"), Cwd: Ptr(cwd)}
}

func window(id string, blocks ...ModelBlock) ModelWindow {
	bs := make([]BlockInfo, len(blocks))
	for i, b := range blocks {
		bs[i] = BlockInfo{BlockID: Ptr(b.ID)}
	}
	return ModelWindow{
		View:   WindowInfo{WindowID: Ptr(id), Label: Ptr(id), Layers: []LayerInfo{{Blocks: bs}}},
		Focus:  blocks[0].ID,
		Blocks: blocks,
	}
}

func checkEvents(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d events %q, want %q", what, len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s %d:\n got %s\nwant %s", what, i, got[i], want[i])
		}
	}
}

// A block that moves to another session reports its process there with the
// next generation, as native Rex does: after session.transfer_window of a
// block at generation 3, the session it joined got generation 4.
func TestTrackerMovedBlockNextGeneration(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
	b1 := ModelBlock{ID: "block:1", Foreground: shellAt(10, "/w")}
	b3 := ModelBlock{ID: "block:3", Foreground: shellAt(30, "/w")}
	b4 := ModelBlock{ID: "block:4", Foreground: shellAt(40, "/w")}
	before := NewModel([]ModelSession{
		{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1), window("window:2", b3)}},
		{ID: "session:2", ActiveWindow: "window:3", Windows: []ModelWindow{window("window:3", b4)}},
	})
	after := NewModel([]ModelSession{
		{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1)}},
		{ID: "session:2", ActiveWindow: "window:3", Windows: []ModelWindow{window("window:3", b4), window("window:2", b3)}},
	})
	r.send(t, tr.Apply(before, noExit))
	evs := r.send(t, tr.Apply(after, noExit))
	checkEvents(t, "process_changed", named(evs, "process_changed"),
		`{"generation":2,"foreground":{"pid":30,"user_id":501,"name":"zsh","argv0":"-zsh","cwd":"/w"}}`)
}

// A foreground process that only changes directory is reported again, as
// native Rex does: after cd /usr in zsh, it sent pwd_changed and then
// process_changed with the next generation, the same pid and cwd /usr.
func TestTrackerProcessNewDirectory(t *testing.T) {
	for _, opts := range []TrackerOptions{{}, {BridgeOrder: true, ChangesOnly: true}} {
		r := newTrackRig(t)
		tr := NewTracker(func(string) string { return "" }, opts)
		model := func(cwd string) *Model {
			b := ModelBlock{ID: "block:1", Pwd: "file://h" + cwd, Foreground: shellAt(10, cwd)}
			return NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b)}}})
		}
		r.send(t, tr.Apply(model("/w"), noExit))
		r.send(t, tr.ProcessChanged("session:1", "block:1", shellAt(10, "/w"), nil))
		evs := r.send(t, tr.Apply(model("/usr"), noExit))
		var names []string
		for _, e := range evs {
			names = append(names, e.Type)
		}
		checkEvents(t, "events", names, "pwd_changed", "process_changed")
		checkEvents(t, "process_changed", named(evs, "process_changed"),
			`{"generation":2,"foreground":{"pid":10,"user_id":501,"name":"zsh","argv0":"-zsh","cwd":"/usr"}}`)
	}
}

// title_changed and pwd_changed name the foreground process as their owner,
// as native Rex does: after printf of a title and cd /usr in zsh pid 12628,
// both events carried "owner":{"pid":12628,"name":"zsh"}. A block with no
// foreground leaves the owner out, as Rex does when it cannot tell.
func TestTrackerTitlePwdOwner(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
	model := func(title, cwd string, fg *Child) *Model {
		b := ModelBlock{ID: "block:1", Title: title, Pwd: "file://h" + cwd, Foreground: fg}
		return NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b)}}})
	}
	r.send(t, tr.Apply(model("", "/w", shellAt(12628, "/w")), noExit))
	evs := r.send(t, tr.Apply(model("scentitle", "/w", shellAt(12628, "/w")), noExit))
	checkEvents(t, "title_changed", named(evs, "title_changed"), `{"title":"scentitle","owner":{"pid":12628,"name":"zsh"}}`)
	evs = r.send(t, tr.Apply(model("scentitle", "/usr", shellAt(12628, "/usr")), noExit))
	checkEvents(t, "pwd_changed", named(evs, "pwd_changed"), `{"pwd":"file://h/usr","owner":{"pid":12628,"name":"zsh"}}`)
	evs = r.send(t, tr.Apply(model("gone", "/tmp", nil), noExit))
	checkEvents(t, "title_changed", named(evs, "title_changed"), `{"title":"gone"}`)
	checkEvents(t, "pwd_changed", named(evs, "pwd_changed"), `{"pwd":"file://h/tmp"}`)
}

// A block that joins a session reports its directory and title there under
// ChangesOnly too, as native Rex does: a new split sent pwd_changed for its
// shell's directory, and a block moved by session.transfer_window sent its
// process, title and directory to the session it joined.
func TestTrackerChangesOnlyJoinedBlockState(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{BridgeOrder: true, ChangesOnly: true})
	b1 := ModelBlock{ID: "block:1", Pwd: "file://h/w", Foreground: shellAt(10, "/w")}
	b2 := ModelBlock{ID: "block:2", Title: "scentitle", Pwd: "file://h/usr", Foreground: shellAt(20, "/usr")}
	r.send(t, tr.Apply(NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1)}}}), noExit))
	evs := r.send(t, tr.Apply(NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1, b2)}}}), noExit))
	checkEvents(t, "title_changed", named(evs, "title_changed"), `{"title":"scentitle","owner":{"pid":20,"name":"zsh"}}`)
	checkEvents(t, "pwd_changed", named(evs, "pwd_changed"), `{"pwd":"file://h/usr","owner":{"pid":20,"name":"zsh"}}`)
}

// A session destroyed on request closes its blocks without child_exited, as
// native Rex sent only block_closed and session_destroyed for
// session.destroy. A session whose programs exited on their own still says
// how they exited.
func TestTrackerDestroyedSessionNoChildExited(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
	b1 := ModelBlock{ID: "block:1", Foreground: shellAt(10, "/w")}
	b2 := ModelBlock{ID: "block:2", Foreground: shellAt(20, "/w")}
	two := NewModel([]ModelSession{
		{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1)}},
		{ID: "session:2", ActiveWindow: "window:2", Windows: []ModelWindow{window("window:2", b2)}},
	})
	exited := func(string) (*ChildExited, bool) { return &ChildExited{ExitCode: -1, Error: Ptr("signal 1")}, true }
	r.send(t, tr.Apply(two, exited))
	tr.Destroying("session:1")
	evs := r.send(t, tr.Apply(NewModel([]ModelSession{two.Sessions[1]}), exited))
	checkEvents(t, "child_exited", named(evs, "child_exited"))
	checkEvents(t, "block_closed", named(evs, "block_closed"),
		`{"block_id":"block:1","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","reason":"session"}`)
	evs = r.send(t, tr.Apply(NewModel(nil), exited))
	checkEvents(t, "block_closed", named(evs, "block_closed"),
		`{"block_id":"block:2","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","reason":"exit"}`)
	checkEvents(t, "child_exited", named(evs, "child_exited"), `{"exit_code":-1,"error":"signal 1"}`)
}

// block_created and block_closed name the block's creator, flavor and label,
// as Rex 1.1.0-preview.4 sends for a new split, a block whose program
// exited, and the blocks of a destroyed session, whatever order a backend's
// changes take. block_created says the block presents a terminal and
// takes files, folders and text dropped on it, and
// block_closed why it closed: exit when its program ended, session when its
// session did.
func TestTrackerBlockCreatedClosedForm(t *testing.T) {
	for _, opts := range []TrackerOptions{{}, {BridgeOrder: true, ChangesOnly: true}} {
		r := newTrackRig(t)
		tr := NewTracker(func(string) string { return "" }, opts)
		b1 := ModelBlock{ID: "block:1", Label: "shell"}
		b2 := ModelBlock{ID: "block:2", Label: "logs"}
		one := NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1)}}})
		two := NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1, b2)}}})
		r.send(t, tr.Apply(one, noExit))
		evs := r.send(t, tr.Apply(two, noExit))
		checkEvents(t, "block_created", named(evs, "block_created"),
			`{"block_id":"block:2","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","label":"logs","ui":["terminal"],"drop":["file","directory","text/plain"]}`)
		evs = r.send(t, tr.Apply(one, func(string) (*ChildExited, bool) { return &ChildExited{}, true }))
		checkEvents(t, "block_closed", named(evs, "block_closed"),
			`{"block_id":"block:2","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","label":"logs","reason":"exit"}`)
		evs = r.send(t, tr.Apply(NewModel(nil), noExit))
		checkEvents(t, "block_closed", named(evs, "block_closed"),
			`{"block_id":"block:1","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","label":"shell","reason":"session"}`)
	}
}

// A block that leaves its session without its program exiting closed on
// request, as Rex 1.1.0-preview.2 said for block.close, session.close_window
// and the session a window left with session.transfer_window.
func TestTrackerBlockClosedOnRequest(t *testing.T) {
	for _, opts := range []TrackerOptions{{}, {BridgeOrder: true, ChangesOnly: true}} {
		r := newTrackRig(t)
		tr := NewTracker(func(string) string { return "" }, opts)
		b1 := ModelBlock{ID: "block:1", Label: "one"}
		b2 := ModelBlock{ID: "block:2", Label: "two"}
		b3 := ModelBlock{ID: "block:3", Label: "three"}
		r.send(t, tr.Apply(NewModel([]ModelSession{
			{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1, b2), window("window:2", b3)}},
			{ID: "session:2", ActiveWindow: "window:3", Windows: []ModelWindow{window("window:3", ModelBlock{ID: "block:4", Label: "four"})}},
		}), noExit))
		evs := r.send(t, tr.Apply(NewModel([]ModelSession{
			{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b1)}},
			{ID: "session:2", ActiveWindow: "window:3", Windows: []ModelWindow{window("window:3", ModelBlock{ID: "block:4", Label: "four"}), window("window:2", b3)}},
		}), noExit))
		var closed []string
		for _, e := range evs {
			if e.Type == "block_closed" {
				closed = append(closed, e.Session+" "+string(e.Payload))
			}
		}
		slices.Sort(closed)
		checkEvents(t, "block_closed", closed,
			`session:1 {"block_id":"block:2","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","label":"two","reason":"request"}`,
			`session:1 {"block_id":"block:3","creator_name":"com.superlogical.terminal","flavor":"com.superlogical.terminal.shell","label":"three","reason":"request"}`)
	}
}

// Every block in a view presents a terminal, as Rex 1.1.0-preview.2's
// session.view said with "ui":["terminal"].
func TestTrackerViewBlocksPresentATerminal(t *testing.T) {
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
	m := NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", ModelBlock{ID: "block:1"}, ModelBlock{ID: "block:2"})}}})
	tr.Apply(m, noExit)
	v, ok := tr.View(m, "session:1")
	if !ok {
		t.Fatal("no view of session:1")
	}
	for _, b := range v.Windows[0].Layers[0].Blocks {
		if !slices.Equal(b.Ui, []string{"terminal"}) {
			t.Errorf("block %s ui = %q, want [terminal]", Val(b.BlockID), b.Ui)
		}
	}
}

// process_changed carries the foreground's ancestors next to it, as native
// Rex sent btop's [zsh, login] when btop started, and again when the block
// joined another session.
func TestTrackerProcessAncestors(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
	anc := []Process{{PID: 2523, UserID: 501, Name: "zsh"}, {PID: 2522, Name: "login"}}
	btop := &Child{PID: 2614, UserID: 501, Name: "btop"}
	model := func(fg *Child, ancestors []Process, sid string) *Model {
		b := ModelBlock{ID: "block:1", Foreground: fg, Ancestors: ancestors}
		return NewModel([]ModelSession{{ID: sid, ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b)}}})
	}
	r.send(t, tr.Apply(model(shellAt(2523, "/w"), anc[1:], "session:1"), noExit))
	want := `{"generation":2,"foreground":{"pid":2614,"user_id":501,"name":"btop"},"ancestors":[{"pid":2523,"user_id":501,"name":"zsh"},{"pid":2522,"user_id":0,"name":"login"}]}`
	evs := r.send(t, tr.ProcessChanged("session:1", "block:1", btop, anc))
	checkEvents(t, "process_changed", named(evs, "process_changed"), want)
	evs = r.send(t, tr.Apply(model(btop, anc, "session:2"), noExit))
	checkEvents(t, "process_changed", named(evs, "process_changed"),
		`{"generation":3,"foreground":{"pid":2614,"user_id":501,"name":"btop"},"ancestors":[{"pid":2523,"user_id":501,"name":"zsh"},{"pid":2522,"user_id":0,"name":"login"}]}`)
}

// A reused PID with the same name, argv0 and directory still emits
// process_changed when its executable path or invoked path changed.
func TestTrackerProcessSamePIDNewPath(t *testing.T) {
	for _, opts := range []TrackerOptions{{}, {BridgeOrder: true, ChangesOnly: true}} {
		r := newTrackRig(t)
		tr := NewTracker(func(string) string { return "" }, opts)
		fg := func(path, invoked string) *Child {
			return &Child{
				PID: 2614, UserID: 501, Name: "btop", Argv0: Ptr("btop"), Cwd: Ptr("/w"),
				Path: Ptr(path), InvokedPath: Ptr(invoked),
			}
		}
		model := func(c *Child) *Model {
			b := ModelBlock{ID: "block:1", Foreground: c}
			return NewModel([]ModelSession{{ID: "session:1", ActiveWindow: "window:1", Windows: []ModelWindow{window("window:1", b)}}})
		}
		v1 := fg("/opt/homebrew/Cellar/btop/1.4.8/bin/btop", "/opt/homebrew/bin/btop")
		v2 := fg("/opt/homebrew/Cellar/btop/1.4.9/bin/btop", "/opt/homebrew/bin/btop")
		v3 := fg("/opt/homebrew/Cellar/btop/1.4.9/bin/btop", "/usr/local/bin/btop")
		r.send(t, tr.Apply(model(v1), noExit))
		r.send(t, tr.ProcessChanged("session:1", "block:1", v1, nil))

		evs := r.send(t, tr.Apply(model(v2), noExit))
		checkEvents(t, "apply new path", named(evs, "process_changed"),
			`{"generation":2,"foreground":{"pid":2614,"user_id":501,"name":"btop","path":"/opt/homebrew/Cellar/btop/1.4.9/bin/btop","invoked_path":"/opt/homebrew/bin/btop","argv0":"btop","cwd":"/w"}}`)

		evs = r.send(t, tr.ProcessChanged("session:1", "block:1", v3, nil))
		checkEvents(t, "ProcessChanged new invoked_path", named(evs, "process_changed"),
			`{"generation":3,"foreground":{"pid":2614,"user_id":501,"name":"btop","path":"/opt/homebrew/Cellar/btop/1.4.9/bin/btop","invoked_path":"/usr/local/bin/btop","argv0":"btop","cwd":"/w"}}`)
	}
}

func TestTrackerApplyUpdates(t *testing.T) {
	r := newTrackRig(t)
	tr := NewTracker(func(string) string { return "" }, TrackerOptions{BridgeOrder: true, ChangesOnly: true})
	first := ModelSession{ID: "s1", Label: "one", Windows: []ModelWindow{window("w1", ModelBlock{ID: "a"})}}
	second := ModelSession{ID: "s2", Windows: []ModelWindow{window("w2", ModelBlock{ID: "b"})}}
	old := NewModel([]ModelSession{first, second})
	tr.Apply(old, noExit)
	rev1, rev2 := tr.Rev("s1"), tr.Rev("s2")
	first.Label = "renamed"
	second.Windows = []ModelWindow{window("w2", ModelBlock{ID: "b", Pwd: "file://h/tmp"})}

	// A structural change late in a batch must leave earlier revisions intact.
	split := ModelSession{ID: "s2", Windows: []ModelWindow{window("w2", ModelBlock{ID: "other"})}}
	if m, ev := tr.ApplyUpdates(old, []ModelSession{first, split}, noExit); m != nil || len(ev) != 0 || tr.Rev("s1") != rev1 {
		t.Fatal("partial change before falling back to the full model")
	}
	next, es := tr.ApplyUpdates(old, []ModelSession{first, second}, noExit)
	if next == nil || tr.Rev("s1") <= rev1 || tr.Rev("s2") != rev2 {
		t.Fatal("only the rename should advance a revision")
	}
	var names []string
	for _, e := range r.send(t, es) {
		names = append(names, e.Session+"/"+e.Type)
	}
	checkEvents(t, "events", names, "s2/pwd_changed", "s1/session_label_changed", "s1/session_view_changed")
	_, _, before := old.Block("b")
	_, _, after := next.Block("b")
	if old.Session("s1").Label != "one" || before.Pwd != "" || after.Pwd != "file://h/tmp" {
		t.Fatal("old and new models must resolve their own block state")
	}
	if events := tr.Apply(NewModel([]ModelSession{first, second}), noExit); len(events) != 0 {
		t.Fatal("full refresh repeated an incremental event")
	}
}
