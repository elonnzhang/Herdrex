// Package tmux serves Rex's calls on top of a tmux server, as a backend
// embedding backend.Common. A tmux session is a Rex session, a tmux window a
// Rex window and a tmux pane a Rex block. Rex's floating layers have no tmux
// counterpart, so each is a pane of a window of its own that carries user
// options naming the window it floats over.
package tmux

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// ResolvedBlock is one live tmux pane.
type ResolvedBlock struct {
	Pane  tmuxctl.Pane
	Addr  string // the tmux pane id, such as %3
	Label string // Rex block label
	Float bool
	// TmuxWindow is the tmux window the pane is in: the window itself, or the
	// window of its own that a floating pane has.
	TmuxWindow string
	Kind       backend.Kind // set by the backend after Resolve
}

// ResolvedWindow is one Rex window: a tmux window and the floating panes
// that lie over it.
type ResolvedWindow struct {
	Key                string // stable internal key (basis for window_id)
	SessionKey         string
	TmuxID             string // the tmux window of the tiled layout
	Label              string
	Primary            string // the active tiled pane
	Blocks             []ResolvedBlock
	Layout             *tmuxctl.LayoutCell
	FullLayout         *tmuxctl.LayoutCell // unpruned layout when dead sibling panes exist
	Floats             []backend.Float     // back to front
	Zoomed             bool                // tmux has the window zoomed
	NativeWindowActive bool                // tmux window's own active flag before float aggregation
	AutoDockedPane     string              // pane ID if an orphan float promoted to this window
	Tmux               tmuxctl.Window
}

// ResolvedSession is one Rex session: a tmux session.
type ResolvedSession struct {
	Key       string // the tmux session id
	Name      string // the tmux session name
	Label     string
	Windows   []*ResolvedWindow
	HasCustom bool
}

// World is an immutable snapshot of the tmux server as Rex sees it.
type World struct {
	Sessions         []*ResolvedSession
	BySess           map[string]*ResolvedSession
	ByWin            map[string]*ResolvedWindow
	ByAddr           map[string]*ResolvedBlock
	WinOf            map[string]string // addr -> window key
	SessOf           map[string]string // addr -> session key
	TmuxSessionNames map[string]bool   // every tmux session name, including dead-only sessions
	// ByTmuxWin maps a tmux window id to the Rex window it belongs to.
	ByTmuxWin map[string]*ResolvedWindow
}

func numericID(id string) int {
	n, _ := strconv.Atoi(strings.TrimLeft(id, "$@%"))
	return n
}

func windowKey(w tmuxctl.Window) string { return cmp.Or(w.RexWinKey, w.ID) }

func parseBoundsString(s string) ([4]float64, bool) {
	parts := strings.Split(s, ",")
	var b [4]float64
	if len(parts) != 4 {
		return b, false
	}
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return b, false
		}
		b[i] = f
	}
	return b, true
}

func formatBounds(b [4]float64) string {
	parts := make([]string, 4)
	for i, f := range b {
		parts[i] = strconv.FormatFloat(f, 'f', 4, 64)
	}
	return strings.Join(parts, ",")
}

func blockLabel(p tmuxctl.Pane, hostname string) string {
	if p.RexLabel != "" {
		return p.RexLabel
	}
	if p.Title != "" && (hostname == "" || p.Title != hostname) {
		return p.Title
	}
	return cmp.Or(p.CurrentCommand, p.Title, p.ID)
}

// pruneLayout returns a copy of n keeping only leaves in live.
func pruneLayout(n *tmuxctl.LayoutCell, live map[string]bool) *tmuxctl.LayoutCell {
	if n == nil {
		return nil
	}
	if n.IsLeaf() {
		if live[n.PaneID] {
			return &tmuxctl.LayoutCell{PaneID: n.PaneID, Width: n.Width, Height: n.Height}
		}
		return nil
	}
	b := pruneLayout(n.Before, live)
	a := pruneLayout(n.After, live)
	switch {
	case b == nil:
		return a
	case a == nil:
		return b
	}
	return &tmuxctl.LayoutCell{
		Direction: n.Direction,
		Ratio:     n.Ratio,
		Width:     n.Width,
		Height:    n.Height,
		Before:    b,
		After:     a,
	}
}

// fallbackLayout lays panes out in a chain when tmux's layout cannot be read.
func fallbackLayout(addrs []string) *tmuxctl.LayoutCell {
	switch len(addrs) {
	case 0:
		return nil
	case 1:
		return &tmuxctl.LayoutCell{PaneID: addrs[0]}
	}
	return &tmuxctl.LayoutCell{
		Direction: "horizontal",
		Ratio:     1 / float64(len(addrs)),
		Before:    &tmuxctl.LayoutCell{PaneID: addrs[0]},
		After:     fallbackLayout(addrs[1:]),
	}
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

type floatWin struct {
	win  tmuxctl.Window
	pane tmuxctl.Pane
}

// Resolve builds the Rex topology from a tmux snapshot.
func Resolve(snap tmuxctl.Snapshot, hostname string) *World {
	w := &World{
		BySess:           map[string]*ResolvedSession{},
		ByWin:            map[string]*ResolvedWindow{},
		ByAddr:           map[string]*ResolvedBlock{},
		WinOf:            map[string]string{},
		SessOf:           map[string]string{},
		TmuxSessionNames: map[string]bool{},
		ByTmuxWin:        map[string]*ResolvedWindow{},
	}
	sessions := slices.Clone(snap.Sessions)
	slices.SortStableFunc(sessions, func(a, b tmuxctl.Session) int { return cmp.Compare(numericID(a.ID), numericID(b.ID)) })
	for _, s := range sessions {
		w.TmuxSessionNames[s.Name] = true
	}

	// A window linked into several sessions belongs to the first.
	owner := map[string]string{}
	winsBySess := map[string][]tmuxctl.Window{}
	for _, s := range sessions {
		for _, win := range snap.Windows {
			if win.SessionID != s.ID {
				continue
			}
			if _, taken := owner[win.ID]; taken {
				continue
			}
			owner[win.ID] = s.ID
			winsBySess[s.ID] = append(winsBySess[s.ID], win)
		}
	}
	panesOf := map[string][]tmuxctl.Pane{}
	seenPane := map[string]bool{}
	for _, p := range snap.Panes {
		if p.Dead || seenPane[p.ID] || owner[p.WindowID] != p.SessionID {
			continue
		}
		seenPane[p.ID] = true
		panesOf[p.WindowID] = append(panesOf[p.WindowID], p)
	}
	for id := range panesOf {
		slices.SortStableFunc(panesOf[id], func(a, b tmuxctl.Pane) int { return cmp.Compare(a.Index, b.Index) })
	}
	isFloatWin := func(win tmuxctl.Window) bool {
		ps := panesOf[win.ID]
		return len(ps) == 1 && ps[0].FloatParent != ""
	}
	// The keys of the tiled windows of every session: a float whose window
	// is in another session, as while SessionTransferWindow moves them one
	// by one, has lost nothing.
	allTiledKeys := map[string]bool{}
	for _, s := range sessions {
		for _, win := range winsBySess[s.ID] {
			if len(panesOf[win.ID]) > 0 && !isFloatWin(win) {
				allTiledKeys[windowKey(win)] = true
			}
		}
	}

	for _, s := range sessions {
		wins := winsBySess[s.ID]
		slices.SortStableFunc(wins, func(a, b tmuxctl.Window) int { return cmp.Compare(a.Index, b.Index) })

		isCandidate := isFloatWin
		// Tiled windows first, so floats find their parents.
		used := map[string]bool{}
		for _, win := range wins {
			if len(panesOf[win.ID]) > 0 && !isCandidate(win) {
				used[windowKey(win)] = true
			}
		}
		floatsOf := map[string][]floatWin{} // parent key -> floats
		var tiled []tmuxctl.Window
		keyOf := map[string]string{}
		autoDocked := map[string]string{}
		for _, win := range wins {
			ps := panesOf[win.ID]
			if len(ps) == 0 {
				continue
			}
			key := windowKey(win)
			if isCandidate(win) {
				parent := ps[0].FloatParent
				switch {
				case used[parent]:
					floatsOf[parent] = append(floatsOf[parent], floatWin{win, ps[0]})
					continue
				case allTiledKeys[parent]:
					// Its window is in another session: it shows as a window
					// of its own for now, and stays a float.
					key = win.ID
				default:
					// The window it floated over is gone: it docks as a window
					// of its own, keeping that window's identity.
					key = parent
					autoDocked[win.ID] = ps[0].ID
				}
				used[key] = true
			}
			keyOf[win.ID] = key
			tiled = append(tiled, win)
		}
		if len(tiled) == 0 {
			continue
		}

		sess := &ResolvedSession{Key: s.ID, Name: s.Name, Label: s.Name}
		if s.RexLabel != "" && s.RexSyncedName == s.Name {
			sess.Label, sess.HasCustom = s.RexLabel, true
		}
		for _, win := range tiled {
			ps := panesOf[win.ID]
			key := keyOf[win.ID]
			if _, dup := w.ByWin[key]; dup {
				// Another window has the key, as a copy of its options
				// would give it: this one goes by its own id, without the
				// floats, which the first has.
				key = win.ID
				for n := 2; w.ByWin[key] != nil || slices.ContainsFunc(tiled, func(o tmuxctl.Window) bool { return o.ID != win.ID && keyOf[o.ID] == key }); n++ {
					key = win.ID + "#" + strconv.Itoa(n)
				}
				keyOf[win.ID] = key
				delete(autoDocked, win.ID)
			}
			rw := &ResolvedWindow{
				Key:                key,
				SessionKey:         s.ID,
				TmuxID:             win.ID,
				Label:              cmp.Or(win.Name, win.ID),
				Zoomed:             win.Zoomed,
				NativeWindowActive: win.Active,
				AutoDockedPane:     autoDocked[win.ID],
				Tmux:               win,
			}
			addrs := make([]string, 0, len(ps))
			byAddr := map[string]tmuxctl.Pane{}
			liveSet := make(map[string]bool, len(ps))
			for _, p := range ps {
				addrs = append(addrs, p.ID)
				byAddr[p.ID] = p
				liveSet[p.ID] = true
				if p.Active {
					rw.Primary = p.ID
				}
			}
			layout, err := tmuxctl.ParseLayout(win.Layout)
			if err == nil {
				leaves := layout.Leaves(nil)
				if sameSet(leaves, addrs) {
					rw.Layout = layout
					rw.FullLayout = layout
				} else if pruned := pruneLayout(layout, liveSet); pruned != nil && sameSet(pruned.Leaves(nil), addrs) {
					rw.FullLayout = layout
					rw.Layout = pruned
				} else {
					rw.Layout = fallbackLayout(addrs)
				}
			} else {
				rw.Layout = fallbackLayout(addrs)
			}
			for _, id := range rw.Layout.Leaves(nil) {
				p := byAddr[id]
				rw.Blocks = append(rw.Blocks, ResolvedBlock{Pane: p, Addr: id, Label: blockLabel(p, hostname), TmuxWindow: win.ID})
			}
			if rw.Primary == "" && len(rw.Blocks) > 0 {
				rw.Primary = rw.Blocks[0].Addr
			}
			fl := floatsOf[key]
			slices.SortStableFunc(fl, func(a, b floatWin) int {
				return cmp.Or(cmp.Compare(a.pane.FloatZ, b.pane.FloatZ), cmp.Compare(numericID(a.pane.ID), numericID(b.pane.ID)))
			})
			for _, f := range fl {
				if f.win.Active {
					rw.Tmux.Active = true
				}
				bounds, ok := parseBoundsString(f.pane.FloatBounds)
				if !ok {
					bounds = [4]float64{0.15, 0.15, 0.7, 0.7}
				}
				layer := cmp.Or(f.pane.FloatLayer, "layer:"+f.pane.ID)
				rw.Floats = append(rw.Floats, backend.Float{LayerID: layer, PaneID: f.pane.ID, Bounds: bounds, Minimized: f.pane.FloatMinimized})
				rw.Blocks = append(rw.Blocks, ResolvedBlock{Pane: f.pane, Addr: f.pane.ID, Label: blockLabel(f.pane, hostname), Float: true, TmuxWindow: f.win.ID})
			}
			sess.Windows = append(sess.Windows, rw)
			w.ByWin[key] = rw
		}
		w.Sessions = append(w.Sessions, sess)
		w.BySess[sess.Key] = sess
		for _, rw := range sess.Windows {
			w.ByTmuxWin[rw.TmuxID] = rw
			for i := range rw.Blocks {
				blk := &rw.Blocks[i]
				w.ByAddr[blk.Addr] = blk
				w.WinOf[blk.Addr] = rw.Key
				w.SessOf[blk.Addr] = sess.Key
				w.ByTmuxWin[blk.TmuxWindow] = rw
			}
		}
	}
	sortSessionsByOrder(w.Sessions, snap.SessionOrder)
	return w
}

func sortSessionsByOrder(sessions []*ResolvedSession, order []string) {
	if len(order) == 0 || len(sessions) < 2 {
		return
	}
	rank := make(map[string]int, len(order))
	for i, sk := range order {
		rank[sk] = i
	}
	slices.SortStableFunc(sessions, func(a, b *ResolvedSession) int {
		ra, oka := rank[a.Key]
		rb, okb := rank[b.Key]
		switch {
		case oka && okb:
			return cmp.Compare(ra, rb)
		case oka:
			return -1
		case okb:
			return 1
		}
		return 0
	})
}

func (rw *ResolvedWindow) tiledBlocks() []ResolvedBlock {
	var out []ResolvedBlock
	for _, b := range rw.Blocks {
		if !b.Float {
			out = append(out, b)
		}
	}
	return out
}

func (rw *ResolvedWindow) floatOf(addr string) (backend.Float, bool) {
	for _, f := range rw.Floats {
		if f.PaneID == addr {
			return f, true
		}
	}
	return backend.Float{}, false
}

// modelLocked converts the world, with what herdrex keeps of each window, to
// the Rex model. b.mu must be held.
func (b *Backend) modelLocked() *backend.Model {
	w := b.world
	if w == nil {
		return backend.NewModel(nil)
	}
	host := backend.Ptr(b.IDs.HostID)
	sessions := make([]backend.ModelSession, 0, len(w.Sessions))
	for _, s := range w.Sessions {
		ms := b.sessionViewLocked(s, host)
		for i, win := range s.Windows {
			mw := &ms.Windows[i]
			mw.Blocks = slices.Grow(mw.Blocks, len(win.Blocks))
			for _, blk := range win.Blocks {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(blk))
			}
		}
		sessions = append(sessions, ms)
	}
	return backend.NewModel(sessions)
}

// View and Bump only need one session's windows. Look it up again under
// b.mu in case a refresh replaced the world since the request began.
func (b *Backend) viewModelLocked(sk string) *backend.Model {
	if b.world == nil || b.world.BySess[sk] == nil {
		return backend.NewModel(nil)
	}
	s := b.sessionViewLocked(b.world.BySess[sk], backend.Ptr(b.IDs.HostID))
	return backend.NewModel([]backend.ModelSession{s})
}

// sessionViewLocked builds the windows shared by a view and a full refresh.
// Only the full model needs terminal state such as processes and status.
func (b *Backend) sessionViewLocked(s *ResolvedSession, host *string) backend.ModelSession {
	w := b.world
	ms := backend.ModelSession{ID: b.IDs.Rex("session", s.Key), Label: s.Label}
	ms.Windows = slices.Grow(ms.Windows, len(s.Windows))
	for _, win := range s.Windows {
		ws := b.stateLocked(win.Key)
		mw := backend.ModelWindow{View: ws.buildWindow(b.IDs, win, host)}
		focus := ws.Focused
		if w.ByAddr[focus] == nil || w.WinOf[focus] != win.Key {
			focus = win.Primary
		}
		if focus != "" {
			mw.Focus = b.IDs.Rex("block", focus)
		}
		ms.Windows = append(ms.Windows, mw)
	}
	if ak := b.active[s.Key]; ak != "" && w.ByWin[ak] != nil && w.ByWin[ak].SessionKey == s.Key {
		ms.ActiveWindow = b.IDs.Rex("window", ak)
	} else if len(ms.Windows) > 0 {
		ms.ActiveWindow = ms.Windows[0].ID()
	}
	return ms
}

// modelBlockLocked is a pane's terminal state as Rex reports it. b.mu must
// be held.
func (b *Backend) modelBlockLocked(blk ResolvedBlock) backend.ModelBlock {
	id := b.IDs.Rex("block", blk.Addr)
	p := blk.Pane
	mb := backend.ModelBlock{
		ID:    id,
		Label: blk.Label,
		Title: p.Title,
		Size:  b.cellSizeLocked(id),
		Kind:  blk.Kind,
	}
	if blk.Kind.Creator == rex.ViewerCreator {
		// A viewer shows its file as the title, and has no directory or
		// process for Rex to follow.
		mb.Size.Cols, mb.Size.Rows = uint16(p.Width), uint16(p.Height)
		return mb
	}
	mb.Foreground, mb.Ancestors = b.foreground(b.foregroundOf(blk.Addr, p), p)
	mb.Size.Cols, mb.Size.Rows = uint16(p.Width), uint16(p.Height)
	if p.CurrentPath != "" {
		mb.Pwd = b.pwdURL(p.CurrentPath)
	}
	if st, ok := b.statuses[blk.Addr]; ok {
		mb.Status = new(statusRecordOf(st))
	}
	return mb
}

func sessionKeys(w *World) []string {
	if w == nil {
		return nil
	}
	out := make([]string, len(w.Sessions))
	for i, s := range w.Sessions {
		out[i] = s.Key
	}
	return out
}

func pwdOf(blk *ResolvedBlock) string { return blk.Pane.CurrentPath }
