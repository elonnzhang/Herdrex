package herdr

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// The Rex view of Herdr state:
//
//	Herdr workspace -> Rex session
//	Herdr tab       -> Rex window
//	Herdr pane      -> Rex block

func paneLabel(p jsonapi.Pane) string {
	if p.Label != "" {
		return p.Label
	}
	if p.TerminalTitle != "" {
		return p.TerminalTitle
	}
	return p.ID
}

func paneBlock(ids *backend.IDs, p jsonapi.Pane, k backend.Kind) backend.BlockInfo {
	return backend.BlockInfo{
		BlockID:     backend.Ptr(ids.Rex("block", p.ID)),
		Label:       backend.Ptr(kindLabel(p, k)),
		CreatorName: backend.Ptr(k.Creator),
		Flavor:      backend.Ptr(k.Flavor),
		HostID:      backend.Ptr(ids.HostID),
		Ui:          k.UI,
		Drop:        k.Drop,
	}
}

// kindLabel is the label of pane p, a block of kind k: its own, else the
// kind's, else the shell's.
func kindLabel(p jsonapi.Pane, k backend.Kind) string {
	if p.Label == "" && k.Label != "" {
		return k.Label
	}
	return paneLabel(p)
}

// hidden reports whether every pane of the subtree floats.
func hidden(n *jsonapi.LayoutNode, floating map[string]bool) bool {
	if len(floating) == 0 {
		return false
	}
	if n.Type == "pane" {
		return floating[n.PaneID]
	}
	return hidden(n.First, floating) && hidden(n.Second, floating)
}

// layoutNode converts a Herdr layout subtree. A split with a floating side
// gives its whole rect to the other side. Split IDs come from the Herdr path,
// so they stay the same while panes float.
func layoutNode(ids *backend.IDs, n *jsonapi.LayoutNode, r [4]float64, path string, floating map[string]bool) *backend.Layout {
	if hidden(n, floating) {
		return nil
	}
	if n.Type == "pane" {
		return &backend.Layout{Rect: r[:], BlockID: backend.Ptr(ids.Rex("block", n.PaneID))}
	}
	if hidden(n.First, floating) {
		return layoutNode(ids, n.Second, r, path+"1", floating)
	}
	if hidden(n.Second, floating) {
		return layoutNode(ids, n.First, r, path+"0", floating)
	}
	x, y, w, h := r[0], r[1], r[2], r[3]
	dir := "vertical"
	r1, r2 := [4]float64{x, y, w, h * n.Ratio}, [4]float64{x, y + h*n.Ratio, w, h * (1 - n.Ratio)}
	if n.Direction == "right" {
		dir = "horizontal"
		r1, r2 = [4]float64{x, y, w * n.Ratio, h}, [4]float64{x + w*n.Ratio, y, w * (1 - n.Ratio), h}
	}
	return &backend.Layout{Rect: r[:], Split: &backend.Split{
		SplitID:   backend.Ptr(ids.Rex("split", path)),
		Direction: dir,
		Ratio:     n.Ratio,
		Before:    layoutNode(ids, n.First, r1, path+"0", floating),
		After:     layoutNode(ids, n.Second, r2, path+"1", floating),
	}}
}

// splitID is the Rex id of the split at a Herdr layout path: the tab id,
// a slash, then 0 (first) or 1 (second) for each step from the root. Herdr
// tab ids never hold a slash, so tab t1's path 1 cannot read as tab t11.
func splitID(ids *backend.IDs, tab string, path []bool) string {
	var b strings.Builder
	b.Grow(len(tab) + 1 + len(path))
	b.WriteString(tab)
	b.WriteByte('/')
	for _, second := range path {
		if second {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
	}
	return ids.Rex("split", b.String())
}

// tabWindow builds a Rex window from a Herdr tab. floats are the tab's
// floating layers, back to front.
func tabWindow(ids *backend.IDs, t jsonapi.Tab, panes []jsonapi.Pane, l *jsonapi.LayoutNode, floats []backend.Float, kindOf func(jsonapi.Pane) backend.Kind) backend.WindowInfo {
	w := backend.WindowInfo{WindowID: backend.Ptr(ids.Rex("window", t.ID)), Label: backend.Ptr(t.Label)}
	floating := map[string]bool{}
	for _, f := range floats {
		floating[f.PaneID] = true
	}
	blocks := []backend.BlockInfo{}
	byPane := map[string]backend.BlockInfo{}
	for _, p := range panes {
		if p.TabID != t.ID {
			continue
		}
		blk := paneBlock(ids, p, kindOf(p))
		if floating[p.ID] {
			byPane[p.ID] = blk
		} else {
			blocks = append(blocks, blk)
		}
	}
	w.Layers = []backend.LayerInfo{{
		LayerID: backend.Ptr(ids.Rex("layer", t.ID)),
		Kind:    "tiled",
		Bounds:  []float64{0, 0, 1, 1},
		Layout:  layoutNode(ids, l, [4]float64{0, 0, 1, 1}, t.ID+"/", floating),
		Blocks:  blocks,
	}}
	for _, f := range floats {
		blk, ok := byPane[f.PaneID]
		if !ok {
			continue
		}
		w.Layers = append(w.Layers, backend.LayerInfo{
			LayerID: backend.Ptr(f.LayerID),
			Kind:    "floating",
			Bounds:  f.Bounds[:],
			Layout:  &backend.Layout{Rect: f.Bounds[:], BlockID: blk.BlockID},
			Blocks:  []backend.BlockInfo{blk},
			State:   backend.Optional(map[bool]string{true: "minimized"}[f.Minimized]),
		})
	}
	if l.Focused != "" {
		f := ids.Rex("block", l.Focused)
		w.FocusedBlockID = &f
		if l.Zoomed {
			w.ZoomedBlockID = &f
			if !floating[l.Focused] {
				w.TiledZoomedBlockID = &f
			}
		}
	}
	return w
}

// snapshotIndex is immutable and published with its snapshot. Only native
// state is indexed: a view still reads live layouts and applies the current
// floats, zoom and owners.
type snapshotIndex struct {
	*jsonapi.Snapshot
	asked     time.Duration // when this refresh requested session.snapshot
	byID      map[string]*workspaceData
	byTab     map[string][]jsonapi.Pane
	byPane    map[string]*jsonapi.Pane
	sessions  []backend.SessionInfo
	sameOrder bool             // session IDs match the previous snapshot in order
	updates   []*workspaceData // changed workspaces in session order
	places    map[string]rexsvr.Place
	focused   map[string]string
	roots     map[string]*jsonapi.LayoutNode // exports used for this refresh
	viewers   bool                           // whether panes can be viewer blocks this refresh
}

type workspaceData struct {
	ws         jsonapi.Workspace
	tabs       []jsonapi.Tab
	generation uint64 // native revision, separate from the Rex view revision
	panes      []int  // indices in Snapshot.Panes, in native order
	layouts    []jsonapi.TabLayout
	unchanged  bool
}

// compareWorkspace tracks two kinds of changes. Native focus, metadata and
// layout changes advance Hidden even if they have no visible effect. A new
// export or directory needs a new model but may keep the same revision.
// Agent reports are independent of both.
func (s *snapshotIndex) compareWorkspace(ws *workspaceData, prev *snapshotIndex) {
	if prev == nil {
		return
	}
	old := prev.byID[ws.ws.ID]
	if old == nil {
		return
	}
	ws.generation = old.generation + 1
	a, b := old.ws, ws.ws
	if a.ID != b.ID || a.Label != b.Label || a.ActiveTabID != b.ActiveTabID || a.Focused != b.Focused ||
		!maps.Equal(a.Tokens, b.Tokens) || len(old.panes) != len(ws.panes) || !slices.Equal(old.tabs, ws.tabs) ||
		!slices.EqualFunc(old.layouts, ws.layouts, sameLayout) {
		return
	}
	reuse := true
	for i, idx := range ws.panes {
		p, q := s.Panes[idx], prev.Panes[old.panes[i]]
		if p.ID != q.ID || p.TabID != q.TabID || p.Focused != q.Focused || p.Label != q.Label ||
			p.TerminalTitle != q.TerminalTitle || !maps.Equal(p.Tokens, q.Tokens) {
			return
		}
		// A directory change needs the process read again; a change in
		// whether viewers are enabled changes a viewer pane's kind.
		if pwdOf(p) != pwdOf(q) || s.viewers != prev.viewers {
			reuse = false
		}
	}
	ws.generation = old.generation
	for _, tab := range ws.tabs {
		if s.roots[tab.ID] != prev.roots[tab.ID] {
			return
		}
	}
	ws.unchanged = reuse
}

// appendIndexed borrows consecutive entries from the immutable snapshot.
// Cap the slice at its end so that an interleaved group copies on append.
func appendIndexed[T any](group, all []T, i int) []T {
	if len(group) == 0 || (i >= len(group) && &group[0] == &all[i-len(group)]) {
		return all[i-len(group) : i+1 : i+1]
	}
	return append(group, all[i])
}

func (b *Backend) indexSnapshot(s *jsonapi.Snapshot, trees map[string]*jsonapi.LayoutNode, prev *snapshotIndex) *snapshotIndex {
	byID := make(map[string]*workspaceData, len(s.Workspaces))
	workspaces := make([]workspaceData, len(s.Workspaces))
	for i, ws := range s.Workspaces {
		workspaces[i].ws = ws
		byID[ws.ID] = &workspaces[i]
	}
	for i, tab := range s.Tabs {
		if ws := byID[tab.WorkspaceID]; ws != nil {
			ws.tabs = appendIndexed(ws.tabs, s.Tabs, i)
		}
	}
	byPane := make(map[string]*jsonapi.Pane, len(s.Panes))
	byTab := make(map[string][]jsonapi.Pane, len(s.Tabs))
	for i := range s.Panes {
		p := &s.Panes[i]
		byPane[p.ID] = p
		byTab[p.TabID] = appendIndexed(byTab[p.TabID], s.Panes, i)
		if ws := byID[p.WorkspaceID]; ws != nil {
			ws.panes = append(ws.panes, i)
		}
	}
	focused := make(map[string]string, len(s.Layouts))
	for i, l := range s.Layouts {
		if ws := byID[l.WorkspaceID]; ws != nil {
			ws.layouts = appendIndexed(ws.layouts, s.Layouts, i)
		}
		focused[l.TabID] = l.FocusedPaneID
	}
	index := &snapshotIndex{Snapshot: s, byID: byID, byTab: byTab, focused: focused, byPane: byPane, roots: trees,
		viewers: b.ViewersEnabled()}
	sessions := make([]backend.SessionInfo, 0, len(s.Workspaces))
	places := make(map[string]rexsvr.Place, len(s.Workspaces))
	index.sameOrder = prev != nil && len(s.Workspaces) == len(prev.Workspaces)
	for i, ws := range s.Workspaces {
		data := byID[ws.ID]
		index.compareWorkspace(data, prev)
		if index.sameOrder && ws.ID != prev.Workspaces[i].ID {
			index.sameOrder = false
		}
		if index.sameOrder && !data.unchanged {
			index.updates = append(index.updates, data)
		}
		sid := b.IDs.Rex("session", ws.ID)
		sessions = append(sessions, backend.SessionInfo{SessionID: sid, Label: ws.Label})
		at := rexsvr.Place{SessionID: sid}
		for _, tab := range data.tabs {
			if tab.ID != ws.ActiveTabID || tab.ID == "" {
				continue
			}
			at.WindowID = b.IDs.Rex("window", tab.ID)
			if p := byPane[focused[tab.ID]]; p != nil && p.TabID == tab.ID {
				at.BlockID = b.IDs.Rex("block", p.ID)
			}
			break
		}
		places[sid] = at
	}
	index.sessions, index.places = sessions, places
	return index
}

// modelLocked reuses immutable sessions from the last applied model when
// their inputs are unchanged. Returning prev also avoids rebuilding indexes
// and diffing the model on an echo of an already applied change.
func (b *Backend) modelLocked(s *snapshotIndex, prev *backend.Model) *backend.Model {
	if prev != nil && s.sameOrder && len(s.updates) == 0 {
		return prev
	}
	sessions := make([]backend.ModelSession, len(s.sessions))
	for i, info := range s.sessions {
		ws := s.byID[s.Workspaces[i].ID]
		if prev != nil && ws.unchanged {
			if old := prev.Session(info.SessionID); old != nil {
				sessions[i] = *old
				continue
			}
		}
		sessions[i] = b.sessionLocked(s, ws, s.roots)
	}
	return backend.NewModel(sessions)
}

// sessionLocked builds one session, omitting tabs without a tree. A window's
// tiled blocks come in snapshot order, then floats back to front.
// The caller holds b.mu.
func (b *Backend) sessionLocked(s *snapshotIndex, part *workspaceData, trees map[string]*jsonapi.LayoutNode) backend.ModelSession {
	ws := part.ws
	ms := backend.ModelSession{ID: b.IDs.Rex("session", ws.ID), Label: ws.Label, Hidden: strconv.FormatUint(part.generation, 10)}
	for _, t := range part.tabs {
		if trees[t.ID] == nil {
			continue
		}
		panes, l := agree(t.ID, s.byTab[t.ID], trees[t.ID])
		if l == nil {
			continue
		}
		floats := b.floats[t.ID]
		mw := backend.ModelWindow{View: tabWindow(b.IDs, t, panes, l, floats, b.kindOf)}
		b.applyWindowZoomLocked(&mw.View, t.ID, panes, l, floats)
		floating := map[string]bool{}
		for _, f := range floats {
			floating[f.PaneID] = true
		}
		mw.Blocks = make([]backend.ModelBlock, 0, len(s.byTab[t.ID]))
		for _, p := range s.byTab[t.ID] {
			if !floating[p.ID] {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(p))
			}
		}
		for _, f := range floats {
			if p := s.byPane[f.PaneID]; p != nil && p.TabID == t.ID {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(*p))
			}
		}
		if p := s.byPane[s.focused[t.ID]]; p != nil && p.TabID == t.ID {
			mw.Focus = b.IDs.Rex("block", p.ID)
		}
		if t.ID == ws.ActiveTabID {
			ms.ActiveWindow = mw.ID()
		}
		ms.Windows = append(ms.Windows, mw)
	}
	return ms
}

// modelBlockLocked is a pane's terminal state as Rex reports it. Its
// foreground is the one herdrex last read, since the snapshot has none.
// b.mu must be held.
func (b *Backend) modelBlockLocked(p jsonapi.Pane) backend.ModelBlock {
	block := b.IDs.Rex("block", p.ID)
	if k := b.kindOf(p); k.Creator == rex.ViewerCreator {
		// A viewer shows its file as the title, and has no directory or
		// process for Rex to follow.
		return backend.ModelBlock{ID: block, Label: kindLabel(p, k), Title: p.TerminalTitle, Kind: k}
	}
	mb := backend.ModelBlock{ID: block, Label: paneLabel(p), Title: p.TerminalTitle, Foreground: b.fgs[block], Ancestors: b.ancestors[block]}
	if d := pwdOf(p); d != "" {
		mb.Pwd = b.pwdURL(d)
	}
	return mb
}

// tree is a tab's split tree and the snapshot layout it was read for.
type tree struct {
	snap jsonapi.TabLayout
	root *jsonapi.LayoutNode
}

func sameLayout(a, b jsonapi.TabLayout) bool {
	return a.TabID == b.TabID && a.WorkspaceID == b.WorkspaceID && a.FocusedPaneID == b.FocusedPaneID &&
		a.Zoomed == b.Zoomed && slices.Equal(a.Panes, b.Panes)
}

// forLayout reuses the split tree across a focus-only change. Check the
// old export against its snapshot too: Herdr may have changed focus between
// the two reads. Never mutate a root already in use by another reader.
func (c tree) forLayout(l jsonapi.TabLayout) *jsonapi.LayoutNode {
	old := c.snap
	if c.root == nil || old.TabID == "" || old.TabID != l.TabID || old.WorkspaceID != l.WorkspaceID ||
		old.Zoomed != l.Zoomed || !slices.Equal(old.Panes, l.Panes) {
		return nil
	}
	if old.FocusedPaneID == l.FocusedPaneID {
		return c.root
	}
	if l.Zoomed || len(l.Panes) == 0 || old.FocusedPaneID != c.root.Focused ||
		c.root.Zoomed || !hasPane(c.root, l.FocusedPaneID) {
		return nil
	}
	root := *c.root
	root.Focused = l.FocusedPaneID
	return &root
}

// navigationTree reads the split order for a freshly fetched snapshot.
// A view, unlike navigation, must always check for tabs and panes that
// disappeared since the snapshot.
func (b *Backend) navigationTree(ctx context.Context, s *jsonapi.Snapshot, tab string) (*jsonapi.LayoutNode, error) {
	for _, l := range s.Layouts {
		if l.TabID == tab && len(l.Panes) != 0 {
			b.mu.Lock()
			c := b.layoutCache[tab]
			b.mu.Unlock()
			if root := c.forLayout(l); root != nil && root.Focused == l.FocusedPaneID && root.Zoomed == l.Zoomed {
				return root, nil
			}
			break
		}
	}
	return b.H.Layout(ctx, tab)
}

// An export made just after a split/close may have had the right focus
// but a different set of panes from the snapshot it was cached against.
func sameLeaves(root *jsonapi.LayoutNode, panes []jsonapi.LayoutPane) bool {
	ids := leaves(root, nil)
	if len(ids) != len(panes) {
		return false
	}
	left := make(map[string]bool, len(ids))
	for _, id := range ids {
		left[id] = true
	}
	for _, p := range panes {
		if !left[p.PaneID] {
			return false
		}
		delete(left, p.PaneID)
	}
	return true
}

type layoutResult struct {
	root *jsonapi.LayoutNode
	err  error
}

// exports bounds concurrent Herdr RPCs, especially over SSH. The results
// remain in tab order, even when the replies arrive out of order.
func (b *Backend) exports(ctx context.Context, tabs []string) []layoutResult {
	out := make([]layoutResult, len(tabs))
	read := func(i int) {
		out[i].root, out[i].err = b.H.Layout(ctx, tabs[i])
	}
	if len(tabs) == 1 {
		read(0)
		return out
	}
	const workers = 4
	var wg sync.WaitGroup
	for start := range min(workers, len(tabs)) {
		wg.Go(func() {
			for i := start; i < len(tabs); i += workers {
				if err := ctx.Err(); err != nil {
					out[i].err = err
					continue
				}
				read(i)
			}
		})
	}
	wg.Wait()
	return out
}

// trees returns the split tree of each tab of s, asking Herdr with
// layout.export for the tabs whose layout in the snapshot changed since it
// last asked. A tab Herdr has closed since s is left out. When Herdr cannot
// say, a tab keeps the tree it last had, or is left out without one.
func (b *Backend) trees(ctx context.Context, s *jsonapi.Snapshot) map[string]*jsonapi.LayoutNode {
	layouts := make(map[string]jsonapi.TabLayout, len(s.Layouts))
	for _, l := range s.Layouts {
		layouts[l.TabID] = l
	}
	b.mu.Lock()
	out := make(map[string]*jsonapi.LayoutNode, len(s.Tabs))
	var stale []string
	for _, t := range s.Tabs {
		if root := b.layoutCache[t.ID].forLayout(layouts[t.ID]); root != nil {
			out[t.ID] = root
			b.layoutCache[t.ID] = tree{layouts[t.ID], root}
		} else {
			stale = append(stale, t.ID)
		}
	}
	b.mu.Unlock()
	for i, result := range b.exports(ctx, stale) {
		tab, root, err := stale[i], result.root, result.err
		if he := (*jsonapi.Error)(nil); errors.As(err, &he) && he.Code == "layout_not_found" {
			continue
		}
		b.mu.Lock()
		if err != nil {
			log.Printf("layout.export %s: %v", tab, err)
			if c, ok := b.layoutCache[tab]; ok {
				out[tab] = c.root
			}
		} else {
			out[tab] = root
			l := layouts[tab]
			if len(l.Panes) != 0 && (root.Focused != l.FocusedPaneID || root.Zoomed != l.Zoomed || !sameLeaves(root, l.Panes)) {
				// Keep the export for local revision bumps, but retry on
				// the next read even if the snapshot hasn't changed.
				l = jsonapi.TabLayout{}
			}
			b.layoutCache[tab] = tree{l, root}
		}
		b.mu.Unlock()
	}
	return out
}
