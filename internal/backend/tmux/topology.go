// Package tmux serves Rex's calls on top of a tmux server, as a backend
// embedding backend.Common. A tmux session is a Rex session, a tmux window a
// Rex window and a tmux pane a Rex block. Rex's floating layers have no tmux
// counterpart, so each is a pane of a window of its own that carries user
// options naming the window it floats over.
package tmux

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/elonnzhang/herdrex/internal/backend"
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
}

// ResolvedWindow is one Rex window: a tmux window and the floating panes
// that lie over it.
type ResolvedWindow struct {
	Key        string // stable internal key (basis for window_id)
	SessionKey string
	TmuxID     string // the tmux window of the tiled layout
	Label      string
	Primary    string // the active tiled pane
	Blocks     []ResolvedBlock
	Layout     *tmuxctl.LayoutCell
	Floats     []backend.Float // back to front
	Zoomed     bool            // tmux has the window zoomed
	Tmux       tmuxctl.Window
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
	Sessions []*ResolvedSession
	BySess   map[string]*ResolvedSession
	ByWin    map[string]*ResolvedWindow
	ByAddr   map[string]*ResolvedBlock
	WinOf    map[string]string // addr -> window key
	SessOf   map[string]string // addr -> session key
	// ByTmuxWin maps a tmux window id to the Rex window it belongs to.
	ByTmuxWin map[string]*ResolvedWindow
}

type gitCache struct {
	mu    sync.RWMutex
	roots map[string]string // dir -> repo basename ("" if none)
}

func newGitCache() *gitCache { return &gitCache{roots: map[string]string{}} }

func (g *gitCache) repoName(dir string) string {
	if dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	g.mu.RLock()
	if name, ok := g.roots[dir]; ok {
		g.mu.RUnlock()
		return name
	}
	g.mu.RUnlock()
	cur, found := dir, ""
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			found = filepath.Base(cur)
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	g.mu.Lock()
	g.roots[dir] = found
	g.mu.Unlock()
	return found
}

func projectName(cwd string, home string, gc *gitCache) string {
	if cwd == "" {
		return "shell"
	}
	cleaned := filepath.Clean(cwd)
	if home != "" && cleaned == filepath.Clean(home) {
		return "~"
	}
	if gc != nil {
		if repo := gc.repoName(cleaned); repo != "" {
			return repo
		}
	}
	base := filepath.Base(cleaned)
	if base == "" || base == "/" || base == "." {
		return "shell"
	}
	return base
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

func blockLabel(p tmuxctl.Pane) string {
	if p.RexLabel != "" {
		return p.RexLabel
	}
	if p.Title != "" && p.Title != localHostname {
		return p.Title
	}
	return cmp.Or(p.CurrentCommand, p.Title, p.ID)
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
func Resolve(snap tmuxctl.Snapshot) *World {
	w := &World{
		BySess:    map[string]*ResolvedSession{},
		ByWin:     map[string]*ResolvedWindow{},
		ByAddr:    map[string]*ResolvedBlock{},
		WinOf:     map[string]string{},
		SessOf:    map[string]string{},
		ByTmuxWin: map[string]*ResolvedWindow{},
	}
	sessions := slices.Clone(snap.Sessions)
	slices.SortStableFunc(sessions, func(a, b tmuxctl.Session) int { return cmp.Compare(numericID(a.ID), numericID(b.ID)) })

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

	for _, s := range sessions {
		wins := winsBySess[s.ID]
		slices.SortStableFunc(wins, func(a, b tmuxctl.Window) int { return cmp.Compare(a.Index, b.Index) })

		isCandidate := func(win tmuxctl.Window) bool {
			ps := panesOf[win.ID]
			return len(ps) == 1 && ps[0].FloatParent != ""
		}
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
		for _, win := range wins {
			ps := panesOf[win.ID]
			if len(ps) == 0 {
				continue
			}
			key := windowKey(win)
			if isCandidate(win) {
				parent := ps[0].FloatParent
				if used[parent] {
					floatsOf[parent] = append(floatsOf[parent], floatWin{win, ps[0]})
					continue
				}
				// The window it floated over is gone: it docks as a window of
				// its own, keeping that window's identity.
				key = parent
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
			rw := &ResolvedWindow{Key: key, SessionKey: s.ID, TmuxID: win.ID, Label: cmp.Or(win.Name, win.ID), Zoomed: win.Zoomed, Tmux: win}
			addrs := make([]string, 0, len(ps))
			byAddr := map[string]tmuxctl.Pane{}
			for _, p := range ps {
				addrs = append(addrs, p.ID)
				byAddr[p.ID] = p
				if p.Active {
					rw.Primary = p.ID
				}
			}
			layout, err := tmuxctl.ParseLayout(win.Layout)
			if err != nil || !sameSet(layout.Leaves(nil), addrs) {
				layout = fallbackLayout(addrs)
			}
			rw.Layout = layout
			for _, id := range layout.Leaves(nil) {
				p := byAddr[id]
				rw.Blocks = append(rw.Blocks, ResolvedBlock{Pane: p, Addr: id, Label: blockLabel(p), TmuxWindow: win.ID})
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
				rw.Blocks = append(rw.Blocks, ResolvedBlock{Pane: f.pane, Addr: f.pane.ID, Label: blockLabel(f.pane), Float: true, TmuxWindow: f.win.ID})
			}
			if _, dup := w.ByWin[key]; dup {
				continue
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
	return w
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
