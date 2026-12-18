package herdr

import (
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

func paneBlock(ids *backend.IDs, p jsonapi.Pane) rex.Block {
	return rex.Block{
		BlockID:     ids.Rex("block", p.ID),
		Label:       paneLabel(p),
		CreatorName: rex.TerminalCreator,
		Flavor:      rex.ShellFlavor,
		HostID:      ids.HostID,
	}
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
func layoutNode(ids *backend.IDs, n *jsonapi.LayoutNode, r [4]float64, path string, floating map[string]bool) *rex.Node {
	if hidden(n, floating) {
		return nil
	}
	if n.Type == "pane" {
		return &rex.Node{Rect: r, BlockID: ids.Rex("block", n.PaneID)}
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
	return &rex.Node{Rect: r, Split: &rex.Split{
		SplitID:   ids.Rex("split", path),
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
func tabWindow(ids *backend.IDs, t jsonapi.Tab, panes []jsonapi.Pane, l *jsonapi.LayoutNode, floats []backend.Float) rex.Window {
	w := rex.Window{WindowID: ids.Rex("window", t.ID), Label: t.Label}
	floating := map[string]bool{}
	for _, f := range floats {
		floating[f.PaneID] = true
	}
	blocks := []rex.Block{}
	byPane := map[string]rex.Block{}
	for _, p := range panes {
		if p.TabID != t.ID {
			continue
		}
		byPane[p.ID] = paneBlock(ids, p)
		if !floating[p.ID] {
			blocks = append(blocks, paneBlock(ids, p))
		}
	}
	w.Layers = []rex.Layer{{
		LayerID: ids.Rex("layer", t.ID),
		Kind:    "tiled",
		Bounds:  [4]float64{0, 0, 1, 1},
		Layout:  layoutNode(ids, l, [4]float64{0, 0, 1, 1}, t.ID+"/", floating),
		Blocks:  blocks,
	}}
	for _, f := range floats {
		blk, ok := byPane[f.PaneID]
		if !ok {
			continue
		}
		w.Layers = append(w.Layers, rex.Layer{
			LayerID: f.LayerID,
			Kind:    "floating",
			Bounds:  f.Bounds,
			Layout:  &rex.Node{Rect: f.Bounds, BlockID: blk.BlockID},
			Blocks:  []rex.Block{blk},
			State:   map[bool]string{true: "minimized"}[f.Minimized],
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
