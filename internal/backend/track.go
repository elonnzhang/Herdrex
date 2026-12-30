package backend

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A Tracker keeps what Rex was last told of a backend's sessions: the last
// model, each session's view signature and revision, the active windows and
// session order last announced, and the process last reported for each
// block. From each new model it works out the events native Rex would send.
type Tracker struct {
	owner func(block string) string // Common.Owner
	opts  TrackerOptions

	mu      sync.Mutex
	model   *Model
	sigs    map[string]string // session id -> its view, as JSON with revision 0
	revs    map[string]int64  // session id -> its view's revision
	nextRev int64
	active  map[string]string // session id -> the window last announced active
	procs   map[string]proc   // block id -> the process last reported
	killed  map[string]bool   // sessions destroyed on request, until they go
}

// proc is what process_changed last reported for a block.
type proc struct {
	gen              int64
	pid              int64
	name, argv0, cwd string
	path, invoked    string
}

func procOf(gen int64, fg *Child) proc {
	if fg == nil {
		return proc{gen: gen}
	}
	return proc{
		gen: gen, pid: fg.PID, name: fg.Name, argv0: Val(fg.Argv0), cwd: Val(fg.Cwd),
		path: Val(fg.Path), invoked: Val(fg.InvokedPath),
	}
}

// TrackerOptions are where a backend's block events differ from those hc
// and tmux send.
type TrackerOptions struct {
	// BridgeOrder orders the changes of a session as Herdr's bridge did
	// (sessionDiffLocked).
	BridgeOrder bool
	// ChangesOnly reports a block's process only as it changes: the first
	// model's blocks have no process reported yet, and a refresh compares
	// each block's process with the one last reported, which ProcessChanged
	// may have reported since the last model.
	ChangesOnly bool
}

// NewTracker returns a Tracker whose views give each block the owner that
// owner names, or none for "".
func NewTracker(owner func(block string) string, opts TrackerOptions) *Tracker {
	return &Tracker{
		owner:   owner,
		opts:    opts,
		sigs:    map[string]string{},
		revs:    map[string]int64{},
		nextRev: max(time.Now().UnixMilli(), 1),
		active:  map[string]string{},
		procs:   map[string]proc{},
		killed:  map[string]bool{},
	}
}

// Events are session events and top-level events to send, in order.
type Events []func(*server.Server)

// Send sends the events, once a server is there to send them.
func (es Events) Send(srv *server.Server) {
	if srv == nil {
		return
	}
	for _, e := range es {
		e(srv)
	}
}

func (es *Events) session(sid string, ev SessionEventPayload) {
	*es = append(*es, func(s *server.Server) { SendSessionEvent(s, sid, ev) })
}

func (es *Events) block(sid, block string, p BlockEventPayload) {
	es.session(sid, BlockEventOf(block, p))
}

func (es *Events) top(e func(*server.Server)) { *es = append(*es, e) }

func (t *Tracker) nextRevLocked(sid string) int64 {
	t.nextRev++
	if cur := t.revs[sid]; cur >= t.nextRev {
		t.nextRev = cur + 1
	}
	t.revs[sid] = t.nextRev
	return t.nextRev
}

func (t *Tracker) sigLocked(s *ModelSession) string {
	v := t.viewLocked(s)
	v.Revision = 0
	raw, _ := json.Marshal(v)
	return string(raw) + s.Hidden
}

// Apply takes the next model and returns the events that tell Rex what
// changed since the last: sessions created, destroyed and moved, then each
// block's title, directory, process and size, then each changed session's
// blocks and windows around its session_view_changed. The first model only
// sets where later ones start from. exited reports whether the program of a
// block that is in no session any more exited, with the child_exited to
// send for it, or nil when the backend sent that itself.
func (t *Tracker) Apply(m *Model, exited func(block string) (*ChildExited, bool)) Events {
	t.mu.Lock()
	defer t.mu.Unlock()
	prev := t.model
	sigs := make(map[string]string, len(m.Sessions))
	var created, changed, destroyed []*ModelSession
	for i := range m.Sessions {
		s := &m.Sessions[i]
		sigs[s.ID] = t.sigLocked(s)
		if old, ok := t.sigs[s.ID]; !ok {
			t.nextRevLocked(s.ID)
			created = append(created, s)
		} else if old != sigs[s.ID] {
			t.nextRevLocked(s.ID)
			changed = append(changed, s)
		}
	}
	if prev != nil {
		for i := range prev.Sessions {
			if _, ok := sigs[prev.Sessions[i].ID]; !ok {
				destroyed = append(destroyed, &prev.Sessions[i])
			}
		}
	}
	t.sigs, t.model = sigs, m
	if prev == nil {
		for _, s := range m.Sessions {
			t.active[s.ID] = s.ActiveWindow
			for _, w := range s.Windows {
				for _, b := range w.Blocks {
					if !t.opts.ChangesOnly {
						t.procs[b.ID] = procOf(1, b.Foreground)
					}
				}
			}
		}
		return nil
	}

	var es Events
	for _, s := range created {
		t.active[s.ID] = s.ActiveWindow
		sid, label := s.ID, s.Label
		es.top(func(srv *server.Server) { EmitSessionCreated(srv, sid, label) })
		for _, w := range s.Windows {
			for i := range w.Blocks {
				t.createdLocked(&es, sid, &w.Blocks[i])
			}
		}
		es.session(sid, SessionViewChanged{Revision: t.revs[sid]})
	}
	for _, s := range destroyed {
		sid := s.ID
		for _, w := range s.Windows {
			for i := range w.Blocks {
				b := &w.Blocks[i]
				// A session that went because its programs exited closes
				// their blocks as exited, not with the session.
				reason := BlockClosedSession
				if _, _, cur := m.Block(b.ID); cur == nil && !t.killed[sid] {
					if ce, ok := exited(b.ID); ok {
						reason = BlockClosedExit
						if ce != nil {
							es.block(sid, b.ID, *ce)
						}
					}
				}
				es.session(sid, blockClosed(b, reason))
			}
		}
		es.top(func(srv *server.Server) { EmitSessionDestroyed(srv, sid) })
	}
	sessionMoves(&es, prev, m)
	t.blockDiffsLocked(&es, prev, m.Sessions)
	for _, s := range changed {
		t.sessionDiffLocked(&es, prev.Session(s.ID), s, m, exited)
	}

	for _, s := range prev.Sessions {
		for _, w := range s.Windows {
			for _, b := range w.Blocks {
				if _, _, cur := m.Block(b.ID); cur == nil {
					delete(t.procs, b.ID)
				}
			}
		}
	}
	for _, s := range destroyed {
		delete(t.revs, s.ID)
		delete(t.active, s.ID)
		delete(t.killed, s.ID)
	}
	return es
}

// ApplyUpdates replaces sessions in model order when the caller knows all
// other sessions (including owners and processes) are unchanged. If the
// indexes no longer apply, it returns nil without changing the tracker so
// the caller can build a full model and use Apply.
func (t *Tracker) ApplyUpdates(prev *Model, updates []ModelSession, exited func(string) (*ChildExited, bool)) (*Model, Events) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev == nil || t.model != prev {
		return nil, nil
	}
	last := -1
	for i := range updates {
		s := &updates[i]
		pos, ok := prev.sessions[s.ID]
		if !ok || pos <= last || !samePositions(&prev.Sessions[pos], s) {
			return nil, nil
		}
		last = pos
	}

	// The index maps are immutable. Copy only the session slice so readers
	// of the previous model continue to see their original state.
	next := *prev
	next.Sessions = slices.Clone(prev.Sessions)
	var es Events
	t.blockDiffsLocked(&es, prev, updates)
	for i := range updates {
		s := &updates[i]
		pos := prev.sessions[s.ID]
		next.Sessions[pos] = *s
		sig := t.sigLocked(s)
		if t.sigs[s.ID] != sig {
			t.sigs[s.ID] = sig
			t.nextRevLocked(s.ID)
			t.sessionDiffLocked(&es, &prev.Sessions[pos], s, &next, exited)
		}
	}
	t.model = &next
	return &next, es
}

func samePositions(a, b *ModelSession) bool {
	if len(a.Windows) != len(b.Windows) {
		return false
	}
	for i := range a.Windows {
		x, y := &a.Windows[i], &b.Windows[i]
		if x.ID() != y.ID() || len(x.Blocks) != len(y.Blocks) {
			return false
		}
		for j := range x.Blocks {
			if x.Blocks[j].ID != y.Blocks[j].ID {
				return false
			}
		}
	}
	return true
}

// kind is what b is, a shell unless its Kind says otherwise.
func (b *ModelBlock) kind() Kind {
	if b.Kind.Creator == "" {
		return ShellKind
	}
	return b.Kind
}

// blockClosed is the block_closed event of block b, closed for reason.
func blockClosed(b *ModelBlock, reason string) BlockClosed {
	k := b.kind()
	return BlockClosed{BlockID: b.ID, CreatorName: k.Creator, Flavor: k.Flavor, Label: b.Label, Reason: reason}
}

// createdLocked adds the events that introduce a block to a session: its
// block_created, its process and, when known, its title, directory and
// program status. A block that comes from another session reports its
// process there with the next generation, as native Rex does.
func (t *Tracker) createdLocked(es *Events, sid string, b *ModelBlock) {
	k := b.kind()
	es.session(sid, BlockCreated{
		BlockID: b.ID, CreatorName: k.Creator, Flavor: k.Flavor, Label: b.Label, Ui: k.UI, Drop: k.Drop,
	})
	gen := t.procs[b.ID].gen + 1
	t.procs[b.ID] = procOf(gen, b.Foreground)
	es.block(sid, b.ID, ProcessChanged{Generation: gen, Foreground: b.Foreground, Ancestors: b.Ancestors})
	if b.Title != "" {
		es.block(sid, b.ID, TitleChanged{Title: b.Title, Owner: ownerOf(b.Foreground)})
	}
	if b.Pwd != "" {
		es.block(sid, b.ID, PwdChanged{Pwd: b.Pwd, Owner: ownerOf(b.Foreground)})
	}
	if b.Status != nil {
		es.block(sid, b.ID, ProgramStatusChanged{ID: "", Record: *b.Status, Reason: "report"})
	}
}

// ownerOf is the owner title_changed and pwd_changed name: the foreground
// process, which native Rex names when the shell sets either, or nil when
// none is known.
func ownerOf(fg *Child) *TerminalProgramStatusResultRecordOwner {
	if fg == nil || fg.PID <= 0 {
		return nil
	}
	return &TerminalProgramStatusResultRecordOwner{PID: fg.PID, Name: fg.Name}
}

// sessionMoves emits moves for the sessions outside the longest subsequence
// that kept its order. Created and destroyed sessions have their own events.
func sessionMoves(es *Events, prev, m *Model) {
	if slices.EqualFunc(prev.Sessions, m.Sessions, func(a, b ModelSession) bool { return a.ID == b.ID }) {
		return
	}
	pos := prev.sessions
	seq := make([]string, 0, min(len(pos), len(m.Sessions)))
	ordered := true
	last := -1
	for i := range m.Sessions {
		id := m.Sessions[i].ID
		if at, ok := pos[id]; ok {
			seq = append(seq, id)
			if at < last {
				ordered = false
			}
			last = at
		}
	}
	if ordered {
		return
	}
	keep := LongestRising(seq, pos)
	for i, sid := range slices.Backward(seq) {
		if keep[sid] {
			continue
		}
		var before string
		if i+1 < len(seq) {
			before = seq[i+1]
		}
		es.top(func(srv *server.Server) { EmitSessionMoved(srv, sid, before) })
	}
}

// blockDiffsLocked adds the block events of the blocks in both models: a new
// title, directory, process or size. A process counts as new when its pid,
// name or directory is, or with ChangesOnly when they are not the ones last
// reported; processLocked drops one already reported.
func (t *Tracker) blockDiffsLocked(es *Events, prev *Model, sessions []ModelSession) {
	for _, s := range sessions {
		for _, w := range s.Windows {
			for i := range w.Blocks {
				cb := &w.Blocks[i]
				_, _, ob := prev.Block(cb.ID)
				if ob == nil {
					continue
				}
				if ob.Title != cb.Title {
					es.block(s.ID, cb.ID, TitleChanged{Title: cb.Title, Owner: ownerOf(cb.Foreground)})
				}
				if ob.Pwd != cb.Pwd && cb.Pwd != "" {
					es.block(s.ID, cb.ID, PwdChanged{Pwd: cb.Pwd, Owner: ownerOf(cb.Foreground)})
				}
				o := procOf(0, ob.Foreground)
				if t.opts.ChangesOnly {
					o = t.procs[cb.ID]
				}
				if c := procOf(0, cb.Foreground); o.pid != c.pid || o.name != c.name || o.cwd != c.cwd || o.path != c.path || o.invoked != c.invoked {
					t.processLocked(es, s.ID, cb.ID, cb.Foreground, cb.Ancestors)
				}
				if ob.Size.Cols != cb.Size.Cols || ob.Size.Rows != cb.Size.Rows {
					es.block(s.ID, cb.ID, SizeChangedOf(cb.Size, t.owner(cb.ID) != ""))
				}
			}
		}
	}
}

// sessionDiffLocked adds the events of a session whose view changed: new
// blocks, new and renamed windows, the session's label, closed blocks and
// windows, the active window, then session_view_changed, and last the
// block_closed of blocks whose window closed. Native Rex sends each change
// on its own, so the order of changes that one refresh finds together
// follows each bridge's from before the Tracker: with BridgeOrder the blocks
// whose program exited close first, and closed windows and the active
// window come before the session's label and closed blocks.
func (t *Tracker) sessionDiffLocked(es *Events, ps, cs *ModelSession, m *Model, exited func(string) (*ChildExited, bool)) {
	sid := cs.ID
	var created, windows, label, closed, exits, windowsClosed, active, post Events
	oldWindow := map[string]string{} // block id -> its window id in ps
	for _, w := range ps.Windows {
		for _, b := range w.Blocks {
			oldWindow[b.ID] = w.ID()
		}
	}
	inCur := func(window string) bool { s, _ := m.Window(window); return s != nil && s.ID == sid }
	for _, w := range cs.Windows {
		for i := range w.Blocks {
			if _, ok := oldWindow[w.Blocks[i].ID]; !ok {
				t.createdLocked(&created, sid, &w.Blocks[i])
			}
		}
	}
	oldLabel := map[string]string{}
	for _, w := range ps.Windows {
		oldLabel[w.ID()] = w.Label()
	}
	for _, w := range cs.Windows {
		if l, ok := oldLabel[w.ID()]; !ok {
			windows.session(sid, WindowCreated{WindowID: w.ID(), Label: w.Label()})
		} else if l != w.Label() {
			windows.session(sid, WindowLabelChanged{WindowID: w.ID(), Label: w.Label()})
		}
	}
	if ps.Label != cs.Label {
		label.session(sid, SessionLabelChanged{Label: cs.Label})
	}
	for _, w := range ps.Windows {
		for i := range w.Blocks {
			b := &w.Blocks[i]
			if bs, _, _ := m.Block(b.ID); bs != nil && bs.ID == sid {
				continue
			}
			didExit := false
			if _, _, cur := m.Block(b.ID); cur == nil {
				if ce, ok := exited(b.ID); ok {
					didExit = true
					if ce != nil {
						closed.block(sid, b.ID, *ce)
					}
				}
			}
			reason := BlockClosedRequest
			if didExit {
				reason = BlockClosedExit
			}
			switch {
			case didExit && t.opts.BridgeOrder:
				exits.session(sid, blockClosed(b, reason))
			case inCur(w.ID()):
				closed.session(sid, blockClosed(b, reason))
			default:
				post.session(sid, blockClosed(b, reason))
			}
		}
	}
	for _, w := range ps.Windows {
		if !inCur(w.ID()) {
			windowsClosed.session(sid, WindowClosed{WindowID: w.ID()})
		}
	}
	if a := cs.ActiveWindow; a != "" && inCur(a) && t.active[sid] != a {
		t.active[sid] = a
		active.session(sid, ActiveWindowChanged{WindowID: a})
	} else if len(cs.Windows) == 0 && t.active[sid] != "" {
		// The session's last window left: native Rex announces no window.
		t.active[sid] = ""
		active.session(sid, ActiveWindowChanged{})
	}
	order := []Events{created, windows, label, closed, windowsClosed, active}
	if t.opts.BridgeOrder {
		order = []Events{exits, created, windows, windowsClosed, active, label, closed}
	}
	for _, part := range order {
		*es = append(*es, part...)
	}
	es.session(sid, SessionViewChanged{Revision: t.revs[sid]})
	*es = append(*es, post...)
}

// processLocked adds a process_changed with the next generation when fg is
// not the process last reported for the block.
func (t *Tracker) processLocked(es *Events, sid, block string, fg *Child, ancestors []Process) {
	last, seen := t.procs[block]
	next := procOf(last.gen+1, fg)
	if seen && last.pid == next.pid && last.name == next.name && last.argv0 == next.argv0 && last.cwd == next.cwd && last.path == next.path && last.invoked == next.invoked {
		return
	}
	t.procs[block] = next
	es.block(sid, block, ProcessChanged{Generation: next.gen, Foreground: fg, Ancestors: ancestors})
}

// ProcessChanged returns the process_changed for a foreground process found
// outside a refresh, with its ancestors, or nothing when it is the one last
// reported.
func (t *Tracker) ProcessChanged(sid, block string, fg *Child, ancestors []Process) Events {
	t.mu.Lock()
	defer t.mu.Unlock()
	var es Events
	t.processLocked(&es, sid, block, fg, ancestors)
	return es
}

// Destroying records that session sid is being destroyed on request, so
// that the model that lacks it closes its blocks without child_exited, as
// native Rex does for session.destroy.
func (t *Tracker) Destroying(sid string) {
	t.mu.Lock()
	t.killed[sid] = true
	t.mu.Unlock()
}

// Bump gives session sid of m, the backend's state now, a new revision after
// a change the native side does not show, and returns it with its
// session_view_changed. A session m does not have keeps no revision: Bump
// returns 0.
func (t *Tracker) Bump(m *Model, sid string) (int64, Events) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := m.Session(sid)
	if s == nil {
		return 0, nil
	}
	rev := t.nextRevLocked(sid)
	t.sigs[sid] = t.sigLocked(s)
	var es Events
	es.session(sid, SessionViewChanged{Revision: rev})
	return rev, es
}

// View is session.view for session sid of m, or false when m has no such
// session.
func (t *Tracker) View(m *Model, sid string) (View, bool) {
	s := m.Session(sid)
	if s == nil {
		return View{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewLocked(s), true
}

func (t *Tracker) viewLocked(s *ModelSession) View {
	wins := make([]WindowInfo, 0, len(s.Windows))
	for _, w := range s.Windows {
		wins = append(wins, withOwners(w.View, t.owner))
	}
	v := View{Revision: t.revs[s.ID], SessionID: Ptr(s.ID), Label: Ptr(s.Label), Windows: wins}
	if s.ActiveWindow != "" {
		v.ActiveWindowID = Ptr(s.ActiveWindow)
	}
	return v
}

// withOwners is a copy of w whose blocks name their owners.
func withOwners(w WindowInfo, owner func(string) string) WindowInfo {
	layers := make([]LayerInfo, len(w.Layers))
	for i, l := range w.Layers {
		blocks := make([]BlockInfo, len(l.Blocks))
		for j, b := range l.Blocks {
			b.Owner = Optional(owner(Val(b.BlockID)))
			if b.Ui == nil {
				b.Ui = TerminalUI
			}
			blocks[j] = b
		}
		l.Blocks = blocks
		layers[i] = l
	}
	w.Layers = layers
	return w
}

// NoteActive records that the backend announced window wid as session sid's
// active window itself, so that no refresh announces it again.
func (t *Tracker) NoteActive(sid, wid string) {
	t.mu.Lock()
	t.active[sid] = wid
	t.mu.Unlock()
}

// Rev is session sid's revision, or 0 for a session Rex was never told of.
func (t *Tracker) Rev(sid string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.revs[sid]
}

// Alive reports whether the last model has session sid.
func (t *Tracker) Alive(sid string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.sigs[sid]
	return ok
}

// NextRev is the latest revision given to any session, at least 1.
func (t *Tracker) NextRev() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return max(t.nextRev, 1)
}

// Sessions is how many sessions the last model has.
func (t *Tracker) Sessions() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sigs)
}
