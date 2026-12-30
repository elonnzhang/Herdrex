package herdr

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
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
	byID    map[string]*workspaceData
	byTab   map[string][]jsonapi.Pane
	focused map[string]string
}

type workspaceData struct {
	ws     jsonapi.Workspace
	tabs   []jsonapi.Tab
	hidden string
}

func indexSnapshot(s *jsonapi.Snapshot) *snapshotIndex {
	// Hidden includes native focus and layout changes, but excludes agent
	// and directory changes, which have their own events. Normalize copies
	// for this signature only, keeping the original panes for the blocks.
	type signature struct {
		W jsonapi.Workspace
		T []jsonapi.Tab
		P []jsonapi.Pane
		L []jsonapi.TabLayout
	}
	parts := make(map[string]*signature, len(s.Workspaces))
	for _, ws := range s.Workspaces {
		ws.AgentStatus = ""
		parts[ws.ID] = &signature{W: ws}
	}
	for _, tab := range s.Tabs {
		if part := parts[tab.WorkspaceID]; part != nil {
			part.T = append(part.T, tab)
		}
	}
	byTab := make(map[string][]jsonapi.Pane, len(s.Tabs))
	for i := range s.Panes {
		p := &s.Panes[i]
		byTab[p.TabID] = append(byTab[p.TabID], *p)
		if part := parts[p.WorkspaceID]; part != nil {
			q := *p
			q.AgentStatus, q.Agent, q.DisplayAgent = "", "", ""
			q.CWD, q.ForegroundCWD = "", ""
			part.P = append(part.P, q)
		}
	}
	focused := make(map[string]string, len(s.Layouts))
	for _, l := range s.Layouts {
		if part := parts[l.WorkspaceID]; part != nil {
			part.L = append(part.L, l)
		}
		focused[l.TabID] = l.FocusedPaneID
	}
	byID := make(map[string]*workspaceData, len(parts))
	for _, ws := range s.Workspaces {
		part := parts[ws.ID]
		raw, _ := json.Marshal(part)
		byID[ws.ID] = &workspaceData{ws: ws, tabs: part.T, hidden: string(raw)}
	}
	return &snapshotIndex{Snapshot: s, byID: byID, byTab: byTab, focused: focused}
}

// modelLocked converts the whole snapshot in Herdr's session order.
// The caller holds b.mu.
func (b *Backend) modelLocked(s *snapshotIndex, trees map[string]*jsonapi.LayoutNode) *backend.Model {
	sessions := make([]backend.ModelSession, 0, len(s.Workspaces))
	for _, ws := range s.Workspaces {
		sessions = append(sessions, b.sessionLocked(s, s.byID[ws.ID], trees))
	}
	return backend.NewModel(sessions)
}

// sessionLocked builds one session, omitting tabs without a tree. A window's
// tiled blocks come in snapshot order, then floats back to front.
// The caller holds b.mu.
func (b *Backend) sessionLocked(s *snapshotIndex, part *workspaceData, trees map[string]*jsonapi.LayoutNode) backend.ModelSession {
	ws := part.ws
	ms := backend.ModelSession{ID: b.IDs.Rex("session", ws.ID), Label: ws.Label, Hidden: part.hidden}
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
		inTab := map[string]jsonapi.Pane{}
		for _, p := range s.byTab[t.ID] {
			inTab[p.ID] = p
			if !floating[p.ID] {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(p))
			}
		}
		for _, f := range floats {
			if p, ok := inTab[f.PaneID]; ok {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(p))
			}
		}
		if p, ok := inTab[s.focused[t.ID]]; ok {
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

// trees returns the split tree of each tab of s, asking Herdr with
// layout.export for the tabs whose layout in the snapshot changed since it
// last asked. A tab Herdr has closed since s is left out. When Herdr cannot
// say, a tab keeps the tree it last had, or is left out without one.
func (b *Backend) trees(ctx context.Context, s *jsonapi.Snapshot) map[string]*jsonapi.LayoutNode {
	layouts := map[string]jsonapi.TabLayout{}
	for _, l := range s.Layouts {
		layouts[l.TabID] = l
	}
	b.mu.Lock()
	out := make(map[string]*jsonapi.LayoutNode, len(s.Tabs))
	var stale []string
	for _, t := range s.Tabs {
		if c, ok := b.layoutCache[t.ID]; ok && reflect.DeepEqual(c.snap, layouts[t.ID]) {
			out[t.ID] = c.root
		} else {
			stale = append(stale, t.ID)
		}
	}
	b.mu.Unlock()
	for _, tab := range stale {
		root, err := b.H.Layout(ctx, tab)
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
			b.layoutCache[tab] = tree{layouts[tab], root}
		}
		b.mu.Unlock()
	}
	return out
}
