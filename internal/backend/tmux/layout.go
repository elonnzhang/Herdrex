package tmux

import (
	"math"
	"slices"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// splitRatio holds the last Rex split ratio reported for a tmux split and the
// integer tmux dimensions it came from, so that ±1-cell rounding during window
// resizes does not bounce split ratios back and forth with Rex.
type splitRatio struct {
	dir    string
	leaves string
	ratio  float64
	span   int
	before int
}

// windowState is what the bridge keeps of a window that tmux does not: which
// block Rex has focused (a floating one may be), the zooms that tmux has no
// room for, and stabilized split ratios across window resizes. Callers hold
// Bridge.mu.
type windowState struct {
	Focused       string
	ZoomedAddr    string // tiled zoom, kept here for a window of one pane, which tmux cannot zoom
	FloatZoomAddr string
	ratios        map[string]splitRatio
}

func (ws *windowState) isFloating(win *ResolvedWindow, addr string) bool {
	_, ok := win.floatOf(addr)
	return ok
}

func (ws *windowState) isMinimizedFloat(win *ResolvedWindow, addr string) bool {
	f, ok := win.floatOf(addr)
	return ok && f.Minimized
}

// visibleOrder lists the blocks Rex shows: the tiled ones (only the zoomed
// one when a block is zoomed), then the floats that are not minimized.
func (ws *windowState) visibleOrder(win *ResolvedWindow) []string {
	var out []string
	tiled := win.tiledBlocks()
	zoomed := ""
	for _, b := range tiled {
		if b.Addr == ws.ZoomedAddr {
			zoomed = b.Addr
		}
	}
	if zoomed != "" {
		out = append(out, zoomed)
	} else {
		for _, b := range tiled {
			out = append(out, b.Addr)
		}
	}
	for _, f := range win.Floats {
		if !f.Minimized {
			out = append(out, f.PaneID)
		}
	}
	return out
}

// focusAddr moves focus to addr, keeping Rex 1.0.1's rules for the two
// zooms, and reports whether the state changed.
func (ws *windowState) focusAddr(win *ResolvedWindow, addr string) bool {
	if addr == "" {
		return false
	}
	changed := false
	if ws.isFloating(win, addr) {
		if ws.FloatZoomAddr != "" && ws.FloatZoomAddr != addr {
			ws.FloatZoomAddr = ""
			changed = true
		}
	} else {
		if ws.FloatZoomAddr != "" {
			ws.FloatZoomAddr = ""
			changed = true
		}
		if ws.ZoomedAddr != "" && ws.ZoomedAddr != addr {
			ws.ZoomedAddr = ""
			changed = true
		}
	}
	if ws.Focused != addr {
		ws.Focused = addr
		changed = true
	}
	return changed
}

// reconcile brings the state in line with what tmux now shows.
func (ws *windowState) reconcile(win *ResolvedWindow) {
	tiled := win.tiledBlocks()
	liveTiled := func(addr string) bool {
		for _, b := range tiled {
			if b.Addr == addr {
				return true
			}
		}
		return false
	}
	switch {
	case len(tiled) > 1:
		// tmux owns the zoom of a window of several panes.
		ws.ZoomedAddr = ""
		if win.Zoomed {
			ws.ZoomedAddr = win.Primary
		}
	case !liveTiled(ws.ZoomedAddr):
		ws.ZoomedAddr = ""
	}
	if ws.FloatZoomAddr != "" {
		f, ok := win.floatOf(ws.FloatZoomAddr)
		if !ok || f.Minimized || ws.Focused != ws.FloatZoomAddr {
			ws.FloatZoomAddr = ""
		}
	}
	_, focusedFloat := win.floatOf(ws.Focused)
	switch {
	case ws.Focused == "" || (!liveTiled(ws.Focused) && !focusedFloat):
		ws.Focused = win.Primary
	case focusedFloat && ws.isMinimizedFloat(win, ws.Focused):
		if vis := ws.visibleOrder(win); len(vis) > 0 {
			ws.Focused = vis[0]
		}
	case liveTiled(ws.Focused) && win.Primary != "":
		// The focus follows tmux's active pane.
		ws.Focused = win.Primary
	}
	if ws.ZoomedAddr != "" && ws.Focused != ws.ZoomedAddr && !focusedFloat {
		ws.Focused = ws.ZoomedAddr
	}
	ws.reconcileRatios(win.Layout, win.Key+"/")
}

func (ws *windowState) reconcileRatios(root *tmuxctl.LayoutCell, rootPath string) {
	if root == nil || root.IsLeaf() {
		ws.ratios = nil
		return
	}
	next := make(map[string]splitRatio)
	var walk func(n *tmuxctl.LayoutCell, path string)
	walk = func(n *tmuxctl.LayoutCell, path string) {
		if n == nil || n.IsLeaf() || n.Before == nil || n.After == nil {
			return
		}
		dir := n.Direction
		if dir != "horizontal" {
			dir = "vertical"
		}
		beforeDim, afterDim := n.Before.Height, n.After.Height
		if dir == "horizontal" {
			beforeDim, afterDim = n.Before.Width, n.After.Width
		}
		span := beforeDim + afterDim
		leaves := strings.Join(n.Before.Leaves(nil), ",") + "|" + strings.Join(n.After.Leaves(nil), ",")
		ratio := n.Ratio
		if prev, ok := ws.ratios[path]; ok && prev.dir == dir && prev.leaves == leaves && beforeDim > 0 && afterDim > 0 && prev.span > 0 {
			switch {
			case span == prev.span && beforeDim == prev.before:
				ratio = prev.ratio
			case span != prev.span && math.Abs(float64(beforeDim)-prev.ratio*float64(span)) <= 1.0:
				ratio = prev.ratio
			}
		}
		next[path] = splitRatio{dir: dir, leaves: leaves, ratio: ratio, span: span, before: beforeDim}
		n.Ratio = ratio
		walk(n.Before, path+"0")
		walk(n.After, path+"1")
	}
	walk(root, rootPath)
	ws.ratios = next
}

// buildWindow converts a resolved window into the view's window, without
// the blocks' owners.
func (ws *windowState) buildWindow(ids *backend.IDs, win *ResolvedWindow, hostID *string) backend.WindowInfo {
	block := func(b ResolvedBlock) backend.BlockInfo {
		bid := ids.Rex("block", b.Addr)
		return backend.BlockInfo{
			BlockID:     &bid,
			Label:       backend.Ptr(b.Label),
			CreatorName: backend.Ptr(b.Kind.Creator),
			Flavor:      backend.Ptr(b.Kind.Flavor),
			Ui:          b.Kind.UI,
			Drop:        b.Kind.Drop,
			HostID:      hostID,
		}
	}
	tiledBlocks := []backend.BlockInfo{}
	byAddr := map[string]backend.BlockInfo{}
	for _, b := range win.Blocks {
		rb := block(b)
		byAddr[b.Addr] = rb
		if !b.Float {
			tiledBlocks = append(tiledBlocks, rb)
		}
	}
	rw := backend.WindowInfo{
		WindowID: backend.Ptr(ids.Rex("window", win.Key)),
		Label:    backend.Ptr(win.Label),
		Layers: []backend.LayerInfo{{
			LayerID: backend.Ptr(ids.Rex("layer", win.Key)),
			Kind:    "tiled",
			Bounds:  []float64{0, 0, 1, 1},
			Layout:  toLayout(ids, win.Layout, [4]float64{0, 0, 1, 1}, win.Key+"/"),
			Blocks:  tiledBlocks,
		}},
	}
	for _, f := range win.Floats {
		rb, ok := byAddr[f.PaneID]
		if !ok {
			continue
		}
		layer := backend.LayerInfo{
			LayerID: backend.Ptr(f.LayerID),
			Kind:    "floating",
			Bounds:  f.Bounds[:],
			Layout:  &backend.Layout{Rect: f.Bounds[:], BlockID: rb.BlockID},
			Blocks:  []backend.BlockInfo{rb},
		}
		if f.Minimized {
			layer.State = backend.Ptr("minimized")
		}
		rw.Layers = append(rw.Layers, layer)
	}
	if rb, ok := byAddr[ws.Focused]; ok {
		rw.FocusedBlockID = rb.BlockID
	}
	tiledZoom := ""
	if rb, ok := byAddr[ws.ZoomedAddr]; ok && !ws.isFloating(win, ws.ZoomedAddr) {
		tiledZoom = *rb.BlockID
		rw.TiledZoomedBlockID = backend.Ptr(tiledZoom)
	}
	switch {
	case ws.FloatZoomAddr != "" && ws.Focused == ws.FloatZoomAddr && !ws.isMinimizedFloat(win, ws.FloatZoomAddr):
		if rb, ok := byAddr[ws.FloatZoomAddr]; ok {
			rw.ZoomedBlockID = rb.BlockID
		}
	case tiledZoom != "" && !ws.isFloating(win, ws.Focused):
		rw.ZoomedBlockID = backend.Ptr(tiledZoom)
	}
	return rw
}

func toLayout(ids *backend.IDs, n *tmuxctl.LayoutCell, r [4]float64, path string) *backend.Layout {
	if n == nil {
		return nil
	}
	if n.IsLeaf() {
		return &backend.Layout{Rect: r[:], BlockID: backend.Ptr(ids.Rex("block", n.PaneID))}
	}
	ratio := n.Ratio
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.5
	}
	x, y, w, h := r[0], r[1], r[2], r[3]
	var r1, r2 [4]float64
	dir := n.Direction
	if dir == "horizontal" {
		r1 = [4]float64{x, y, w * ratio, h}
		r2 = [4]float64{x + w*ratio, y, w * (1 - ratio), h}
	} else {
		dir = "vertical"
		r1 = [4]float64{x, y, w, h * ratio}
		r2 = [4]float64{x, y + h*ratio, w, h * (1 - ratio)}
	}
	return &backend.Layout{
		Rect: r[:],
		Split: &backend.Split{
			SplitID:   backend.Ptr(ids.Rex("split", path)),
			Direction: dir,
			Ratio:     ratio,
			Before:    toLayout(ids, n.Before, r1, path+"0"),
			After:     toLayout(ids, n.After, r2, path+"1"),
		},
	}
}

// splitIDForPair returns the Rex split_id of the split that separates the
// leaves a and b.
func splitIDForPair(ids *backend.IDs, n *tmuxctl.LayoutCell, path string, a, b string) string {
	if n == nil || n.IsLeaf() {
		return ""
	}
	if id := splitIDForPair(ids, n.Before, path+"0", a, b); id != "" {
		return id
	}
	if id := splitIDForPair(ids, n.After, path+"1", a, b); id != "" {
		return id
	}
	bl, al := n.Before.Leaves(nil), n.After.Leaves(nil)
	if (slices.Contains(bl, a) && slices.Contains(al, b)) || (slices.Contains(bl, b) && slices.Contains(al, a)) {
		return ids.Rex("split", path)
	}
	return ""
}

// parentSplitID returns the Rex split_id of the split directly holding the
// leaf addr.
func parentSplitID(ids *backend.IDs, n *tmuxctl.LayoutCell, path string, addr string) string {
	if n == nil || n.IsLeaf() {
		return ""
	}
	if (n.Before.IsLeaf() && n.Before.PaneID == addr) || (n.After.IsLeaf() && n.After.PaneID == addr) {
		return ids.Rex("split", path)
	}
	if id := parentSplitID(ids, n.Before, path+"0", addr); id != "" {
		return id
	}
	return parentSplitID(ids, n.After, path+"1", addr)
}

// collectRects gathers the normalized [x, y, w, h] rect of every leaf.
func collectRects(n *tmuxctl.LayoutCell, r [4]float64, out map[string][4]float64) {
	if n == nil {
		return
	}
	if n.IsLeaf() {
		out[n.PaneID] = r
		return
	}
	ratio := n.Ratio
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.5
	}
	x, y, w, h := r[0], r[1], r[2], r[3]
	if n.Direction == "horizontal" {
		collectRects(n.Before, [4]float64{x, y, w * ratio, h}, out)
		collectRects(n.After, [4]float64{x + w*ratio, y, w * (1 - ratio), h}, out)
		return
	}
	collectRects(n.Before, [4]float64{x, y, w, h * ratio}, out)
	collectRects(n.After, [4]float64{x, y + h*ratio, w, h * (1 - ratio)}, out)
}

// neighborInDirection picks the nearest tiled neighbor of src in dir (left,
// right, up, down), wrapping to the far side when wrap is true.
func neighborInDirection(layout *tmuxctl.LayoutCell, src, dir string, wrap bool) string {
	rects := map[string][4]float64{}
	collectRects(layout, [4]float64{0, 0, 1, 1}, rects)
	sr, ok := rects[src]
	if !ok {
		return ""
	}
	const eps = 1e-6
	overlap := func(a0, a1, b0, b1 float64) bool { return a0+eps < b1 && b0+eps < a1 }
	best, bestDist := "", 1e9
	for addr, r := range rects {
		if addr == src {
			continue
		}
		var valid bool
		var dist float64
		switch dir {
		case "right":
			valid = overlap(sr[1], sr[1]+sr[3], r[1], r[1]+r[3]) && r[0] >= sr[0]+sr[2]-eps
			dist = r[0] - (sr[0] + sr[2])
		case "left":
			valid = overlap(sr[1], sr[1]+sr[3], r[1], r[1]+r[3]) && r[0]+r[2] <= sr[0]+eps
			dist = sr[0] - (r[0] + r[2])
		case "down":
			valid = overlap(sr[0], sr[0]+sr[2], r[0], r[0]+r[2]) && r[1] >= sr[1]+sr[3]-eps
			dist = r[1] - (sr[1] + sr[3])
		case "up":
			valid = overlap(sr[0], sr[0]+sr[2], r[0], r[0]+r[2]) && r[1]+r[3] <= sr[1]+eps
			dist = sr[1] - (r[1] + r[3])
		}
		if valid && dist < bestDist {
			best, bestDist = addr, dist
		}
	}
	if best != "" || !wrap {
		return best
	}
	bestKey := 1e9
	for addr, r := range rects {
		if addr == src {
			continue
		}
		var valid bool
		var key float64
		switch dir {
		case "right":
			valid, key = overlap(sr[1], sr[1]+sr[3], r[1], r[1]+r[3]), r[0]
		case "left":
			valid, key = overlap(sr[1], sr[1]+sr[3], r[1], r[1]+r[3]), -(r[0] + r[2])
		case "down":
			valid, key = overlap(sr[0], sr[0]+sr[2], r[0], r[0]+r[2]), r[1]
		case "up":
			valid, key = overlap(sr[0], sr[0]+sr[2], r[0], r[0]+r[2]), -(r[1] + r[3])
		}
		if valid && key < bestKey {
			best, bestKey = addr, key
		}
	}
	return best
}

// findSplit returns the split of the layout that has before in its Before
// side and after in its After side, in direction dir; innermost first.
func findSplit(n *tmuxctl.LayoutCell, dir, before, after string) *tmuxctl.LayoutCell {
	if n == nil || n.IsLeaf() {
		return nil
	}
	if s := findSplit(n.Before, dir, before, after); s != nil {
		return s
	}
	if s := findSplit(n.After, dir, before, after); s != nil {
		return s
	}
	if n.Direction == dir && slices.Contains(n.Before.Leaves(nil), before) && slices.Contains(n.After.Leaves(nil), after) {
		return n
	}
	return nil
}

// targetWindowSize works out the largest window size that fits every tiled
// pane within the size its owner asked for, with a cell for every separator.
// Along the cross axis it takes the smaller side: each Rex block carries its
// own header and card gap, so a split side with more stacked blocks fits fewer
// cells than a single sibling, and taking max would overflow the stacked panes.
func targetWindowSize(n *tmuxctl.LayoutCell, desired map[string]backend.Size) (cols, rows int, ok bool) {
	if n == nil {
		return 0, 0, false
	}
	if n.IsLeaf() {
		d, found := desired[n.PaneID]
		if !found || d.Cols == 0 || d.Rows == 0 {
			return 0, 0, false
		}
		return int(d.Cols), int(d.Rows), true
	}
	c1, r1, ok1 := targetWindowSize(n.Before, desired)
	c2, r2, ok2 := targetWindowSize(n.After, desired)
	switch {
	case ok1 && ok2:
		if n.Direction == "horizontal" {
			return c1 + 1 + c2, min(r1, r2), true
		}
		return min(c1, c2), r1 + 1 + r2, true
	case ok1, ok2:
		ratio := n.Ratio
		if ratio <= 0 || ratio >= 1 {
			ratio = 0.5
		}
		share, c, r := ratio, c1, r1
		if ok2 {
			share, c, r = 1-ratio, c2, r2
		}
		// Only one side is known: the other is taken to have its share.
		if n.Direction == "horizontal" {
			return int(float64(c)/share+0.5) + 1, r, true
		}
		return c, int(float64(r)/share+0.5) + 1, true
	}
	return 0, 0, false
}
