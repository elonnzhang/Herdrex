package hc

import (
	"slices"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// layoutNode is an incremental BSP tree node stored in bridge memory (and
// optionally persisted to hc's "herdrex" core document).
type layoutNode struct {
	Addr      string      `json:"addr,omitempty"`
	Direction string      `json:"direction,omitempty"` // "horizontal" or "vertical"
	Ratio     float64     `json:"ratio,omitempty"`
	Before    *layoutNode `json:"before,omitempty"`
	After     *layoutNode `json:"after,omitempty"`
}

func (n *layoutNode) isLeaf() bool { return n != nil && n.Before == nil && n.After == nil }

func (n *layoutNode) has(addr string) bool {
	if n == nil {
		return false
	}
	if n.isLeaf() {
		return n.Addr == addr
	}
	return n.Before.has(addr) || n.After.has(addr)
}

func (n *layoutNode) leaves(out []string) []string {
	if n == nil {
		return out
	}
	if n.isLeaf() {
		return append(out, n.Addr)
	}
	return n.After.leaves(n.Before.leaves(out))
}

func (n *layoutNode) clone() *layoutNode {
	if n == nil {
		return nil
	}
	c := *n
	c.Before = n.Before.clone()
	c.After = n.After.clone()
	return &c
}

// pruneTree removes leaves not in keep (and deduplicates repeated leaves),
// collapsing single-child splits.
func pruneTree(n *layoutNode, keep map[string]bool) *layoutNode {
	return pruneTreeSeen(n, keep, map[string]bool{})
}

func pruneTreeSeen(n *layoutNode, keep, seen map[string]bool) *layoutNode {
	if n == nil {
		return nil
	}
	if n.isLeaf() {
		if keep[n.Addr] && !seen[n.Addr] {
			seen[n.Addr] = true
			return n
		}
		return nil
	}
	b := pruneTreeSeen(n.Before, keep, seen)
	a := pruneTreeSeen(n.After, keep, seen)
	switch {
	case b == nil:
		return a
	case a == nil:
		return b
	}
	n.Before, n.After = b, a
	return n
}

func removeLeaf(n *layoutNode, addr string) *layoutNode {
	if n == nil {
		return nil
	}
	if n.isLeaf() {
		if n.Addr == addr {
			return nil
		}
		return n
	}
	b := removeLeaf(n.Before, addr)
	a := removeLeaf(n.After, addr)
	switch {
	case b == nil:
		return a
	case a == nil:
		return b
	}
	n.Before, n.After = b, a
	return n
}

// insertMasterStack adds addr into a window's BSP tree using Master-Stack:
//   - empty tree -> single root leaf
//   - single leaf -> horizontal 50/50 split (master left, first child right)
//   - existing horizontal root -> stack vertically on the bottom of root.After
//   - otherwise -> split bottom-right leaf vertically
func insertMasterStack(root *layoutNode, addr string) *layoutNode {
	leaf := &layoutNode{Addr: addr}
	if root == nil {
		return leaf
	}
	if root.isLeaf() {
		return &layoutNode{
			Direction: "horizontal",
			Ratio:     0.5,
			Before:    root,
			After:     leaf,
		}
	}
	// Stack into the right-hand subtree vertically.
	parent := root
	cur := root.After
	for cur != nil && !cur.isLeaf() {
		parent = cur
		cur = cur.After
	}
	if cur == nil {
		parent.After = leaf
		return root
	}
	parent.After = &layoutNode{
		Direction: "vertical",
		Ratio:     0.5,
		Before:    cur,
		After:     leaf,
	}
	return root
}

// insertSplit splits anchor leaf in direction/side/ratio with newAddr, first
// removing any existing occurrence of newAddr to keep leaves unique.
func insertSplit(root *layoutNode, anchor, newAddr, direction, side string, ratio float64) (*layoutNode, bool) {
	if anchor == newAddr {
		return root, false
	}
	if root != nil && !root.has(anchor) {
		return root, false
	}
	if root != nil && root.has(newAddr) {
		root = removeLeaf(root, newAddr)
	}
	return insertSplitNoDup(root, anchor, newAddr, direction, side, ratio)
}

func insertSplitNoDup(root *layoutNode, anchor, newAddr, direction, side string, ratio float64) (*layoutNode, bool) {
	if root == nil {
		return &layoutNode{Addr: newAddr}, true
	}
	if root.isLeaf() {
		if root.Addr != anchor {
			return root, false
		}
		if ratio <= 0 || ratio >= 1 {
			ratio = 0.5
		}
		other := &layoutNode{Addr: newAddr}
		if side == "before" {
			return &layoutNode{Direction: direction, Ratio: ratio, Before: other, After: root}, true
		}
		return &layoutNode{Direction: direction, Ratio: ratio, Before: root, After: other}, true
	}
	if b, ok := insertSplitNoDup(root.Before, anchor, newAddr, direction, side, ratio); ok {
		root.Before = b
		return root, true
	}
	if a, ok := insertSplitNoDup(root.After, anchor, newAddr, direction, side, ratio); ok {
		root.After = a
		return root, true
	}
	return root, false
}

// resizeSplit updates the innermost split in direction with before in Before
// and after in After.
func resizeSplit(n *layoutNode, dir, before, after string, ratio float64) bool {
	if n == nil || n.isLeaf() {
		return false
	}
	if resizeSplit(n.Before, dir, before, after, ratio) {
		return true
	}
	if resizeSplit(n.After, dir, before, after, ratio) {
		return true
	}
	if n.Direction == dir && n.Before.has(before) && n.After.has(after) {
		n.Ratio = ratio
		return true
	}
	return false
}

// swapLeaves swaps two terminal addresses in-place.
func swapLeaves(n *layoutNode, a, b string) bool {
	if a == b || !n.has(a) || !n.has(b) {
		return false
	}
	var walk func(*layoutNode)
	walk = func(cur *layoutNode) {
		if cur == nil {
			return
		}
		if cur.isLeaf() {
			switch cur.Addr {
			case a:
				cur.Addr = b
			case b:
				cur.Addr = a
			}
			return
		}
		walk(cur.Before)
		walk(cur.After)
	}
	walk(n)
	return true
}

// replaceLeaf replaces leaf oldAddr with newAddr in-place.
func replaceLeaf(n *layoutNode, oldAddr, newAddr string) bool {
	if n == nil || oldAddr == "" || newAddr == "" {
		return false
	}
	if n.isLeaf() {
		if n.Addr == oldAddr {
			n.Addr = newAddr
			return true
		}
		return false
	}
	if replaceLeaf(n.Before, oldAddr, newAddr) {
		return true
	}
	return replaceLeaf(n.After, oldAddr, newAddr)
}

// windowState holds bridge-owned layout state for one ResolvedWindow.
type windowState struct {
	Tree          *layoutNode     `json:"tree,omitempty"`
	Focused       string          `json:"focused,omitempty"`
	ZoomedAddr    string          `json:"zoomed_addr,omitempty"`
	FloatZoomAddr string          `json:"float_zoom_addr,omitempty"`
	Floats        []backend.Float `json:"floats,omitempty"`
}

func (ws *windowState) clone() *windowState {
	if ws == nil {
		return nil
	}
	return &windowState{
		Tree:          ws.Tree.clone(),
		Focused:       ws.Focused,
		ZoomedAddr:    ws.ZoomedAddr,
		FloatZoomAddr: ws.FloatZoomAddr,
		Floats:        slices.Clone(ws.Floats),
	}
}

func (ws *windowState) isFloating(addr string) bool {
	for _, f := range ws.Floats {
		if f.PaneID == addr {
			return true
		}
	}
	return false
}

func (ws *windowState) isMinimizedFloat(addr string) bool {
	for _, f := range ws.Floats {
		if f.PaneID == addr {
			return f.Minimized
		}
	}
	return false
}

// focusAddrLocked moves window focus to addr while maintaining Rex 1.0.1
// dual-zoom and floating layer invariants. Callers must hold Bridge.mu.
func (ws *windowState) focusAddrLocked(addr string) bool {
	if addr == "" {
		return false
	}
	changed := false
	floatIdx := -1
	for i, f := range ws.Floats {
		if f.PaneID == addr {
			floatIdx = i
			break
		}
	}
	if floatIdx >= 0 {
		f := ws.Floats[floatIdx]
		if f.Minimized {
			f.Minimized = false
			ws.Floats[floatIdx].Minimized = false
			changed = true
		}
		if floatIdx != len(ws.Floats)-1 {
			ws.Floats = append(ws.Floats[:floatIdx], ws.Floats[floatIdx+1:]...)
			ws.Floats = append(ws.Floats, f)
			changed = true
		}
		if ws.FloatZoomAddr != "" && ws.FloatZoomAddr != addr {
			ws.FloatZoomAddr = ""
			changed = true
		}
		if ws.Focused != addr {
			ws.Focused = addr
			changed = true
		}
		return changed
	}
	if ws.FloatZoomAddr != "" {
		ws.FloatZoomAddr = ""
		changed = true
	}
	if ws.ZoomedAddr != "" && ws.ZoomedAddr != addr {
		ws.ZoomedAddr = ""
		changed = true
	}
	if ws.Focused != addr {
		ws.Focused = addr
		changed = true
	}
	return changed
}

// afterCloseLocked removes addr from ws after it has been killed and keeps
// zoom and minimized-float focus invariants intact. Callers must hold Bridge.mu.
func (ws *windowState) afterCloseLocked(win *ResolvedWindow, addr string) {
	ws.Floats = slices.DeleteFunc(ws.Floats, func(f backend.Float) bool {
		return f.PaneID == addr
	})
	ws.Tree = removeLeaf(ws.Tree, addr)
	if ws.FloatZoomAddr == addr {
		ws.FloatZoomAddr = ""
	}
	if ws.ZoomedAddr == addr {
		ws.ZoomedAddr = ""
	}
	var remWin *ResolvedWindow
	var live map[string]bool
	if win != nil {
		rem := &ResolvedWindow{
			Key:        win.Key,
			SessionKey: win.SessionKey,
			Machine:    win.Machine,
			Label:      win.Label,
		}
		live = make(map[string]bool, len(win.Blocks))
		for _, blk := range win.Blocks {
			if blk.Addr == addr {
				continue
			}
			rem.Blocks = append(rem.Blocks, blk)
			live[blk.Addr] = true
		}
		remWin = rem
	}
	nextVis := ws.visibleOrder(remWin)
	if len(nextVis) == 0 {
		for i := len(ws.Floats) - 1; i >= 0; i-- {
			if ws.Floats[i].Minimized && (live == nil || live[ws.Floats[i].PaneID]) {
				ws.Floats[i].Minimized = false
				ws.Focused = ws.Floats[i].PaneID
				return
			}
		}
		if ws.Focused == addr {
			ws.Focused = ""
		}
		return
	}
	if ws.Focused == addr || ws.Focused == "" || ws.isMinimizedFloat(ws.Focused) {
		ws.focusAddrLocked(nextVis[0])
	}
}

func (ws *windowState) visibleOrder(w *ResolvedWindow) []string {
	floating := make(map[string]bool, len(ws.Floats))
	for _, f := range ws.Floats {
		floating[f.PaneID] = true
	}
	var live map[string]bool
	if w != nil {
		live = make(map[string]bool, len(w.Blocks))
		for _, blk := range w.Blocks {
			live[blk.Addr] = true
		}
	}
	var tiled []string
	zoomInTiled := false
	for _, addr := range ws.Tree.leaves(nil) {
		if floating[addr] {
			continue
		}
		if live != nil && !live[addr] {
			continue
		}
		tiled = append(tiled, addr)
		if addr == ws.ZoomedAddr {
			zoomInTiled = true
		}
	}
	var out []string
	if ws.ZoomedAddr != "" && !floating[ws.ZoomedAddr] && (live == nil || live[ws.ZoomedAddr]) && (zoomInTiled || ws.Tree == nil) {
		out = append(out, ws.ZoomedAddr)
	} else {
		out = append(out, tiled...)
	}
	for _, f := range ws.Floats {
		if f.Minimized {
			continue
		}
		if live != nil && !live[f.PaneID] {
			continue
		}
		out = append(out, f.PaneID)
	}
	return out
}

// reconcile brings ws in sync with w's current live terminals without
// discarding custom split ratios, swaps, focus, zoom, or floating layers.
func (ws *windowState) reconcile(w *ResolvedWindow) {
	ws.reconcileAt(w, 0, nil)
}

func (ws *windowState) reconcileAt(w *ResolvedWindow, asked time.Duration, addrBorn map[string]time.Duration) {
	live := make(map[string]bool, len(w.Blocks))
	keep := make(map[string]bool, len(w.Blocks))
	for _, blk := range w.Blocks {
		live[blk.Addr] = true
		keep[blk.Addr] = true
	}
	prefix := w.Key + "\x00"
	for key, born := range addrBorn {
		if born > asked && strings.HasPrefix(key, prefix) {
			keep[strings.TrimPrefix(key, prefix)] = true
		}
	}
	ws.Floats = slices.DeleteFunc(ws.Floats, func(f backend.Float) bool {
		return !keep[f.PaneID]
	})
	// Guarantee at least one live block remains tiled so Layers[0].Layout is
	// never null and floats are never permanently trapped without a tiled anchor.
	if len(w.Blocks) > 0 && len(ws.Floats) > 0 {
		floating := make(map[string]bool, len(ws.Floats))
		for _, f := range ws.Floats {
			floating[f.PaneID] = true
		}
		hasLiveTiled := false
		for _, blk := range w.Blocks {
			if !floating[blk.Addr] {
				hasLiveTiled = true
				break
			}
		}
		if !hasLiveTiled {
			for i, f := range ws.Floats {
				if live[f.PaneID] {
					ws.Floats = slices.Delete(ws.Floats, i, i+1)
					break
				}
			}
		}
	}
	ws.Tree = pruneTree(ws.Tree, keep)
	for _, blk := range w.Blocks {
		if !ws.Tree.has(blk.Addr) {
			ws.Tree = insertMasterStack(ws.Tree, blk.Addr)
		}
	}
	if ws.ZoomedAddr != "" && (!keep[ws.ZoomedAddr] || ws.isFloating(ws.ZoomedAddr)) {
		ws.ZoomedAddr = ""
	}
	if ws.FloatZoomAddr != "" && (!keep[ws.FloatZoomAddr] || !ws.isFloating(ws.FloatZoomAddr) || ws.isMinimizedFloat(ws.FloatZoomAddr)) {
		ws.FloatZoomAddr = ""
	}
	vis := ws.visibleOrder(w)
	if len(vis) == 0 {
		for i := len(ws.Floats) - 1; i >= 0; i-- {
			if ws.Floats[i].Minimized && live[ws.Floats[i].PaneID] {
				ws.Floats[i].Minimized = false
				ws.Focused = ws.Floats[i].PaneID
				vis = ws.visibleOrder(w)
				break
			}
		}
	}
	if ws.Focused == "" || !keep[ws.Focused] || (ws.isMinimizedFloat(ws.Focused) && len(vis) > 0) {
		if len(vis) > 0 {
			ws.Focused = vis[0]
		} else {
			ws.Focused = w.Primary
		}
	}
	if ws.FloatZoomAddr != "" && ws.FloatZoomAddr != ws.Focused {
		ws.FloatZoomAddr = ""
	}
}

// buildWindow converts ResolvedWindow + windowState into the view's window,
// without the blocks' owners.
func (ws *windowState) buildWindow(ids *backend.IDs, w *ResolvedWindow) backend.WindowInfo {
	floating := make(map[string]bool, len(ws.Floats))
	for _, f := range ws.Floats {
		floating[f.PaneID] = true
	}
	creator, flavor, host := backend.Ptr(rex.TerminalCreator), backend.Ptr(rex.ShellFlavor), backend.Ptr(ids.HostID)
	byAddr := make(map[string]backend.BlockInfo, len(w.Blocks))
	tiledBlocks := make([]backend.BlockInfo, 0, len(w.Blocks))
	for _, blk := range w.Blocks {
		bid := ids.Rex("block", blk.Addr)
		rb := backend.BlockInfo{
			BlockID:     backend.Ptr(bid),
			Label:       backend.Optional(blk.Label),
			CreatorName: creator,
			Flavor:      flavor,
			HostID:      host,
		}
		byAddr[blk.Addr] = rb
		if !floating[blk.Addr] {
			tiledBlocks = append(tiledBlocks, rb)
		}
	}
	// Exclude floating blocks AND any freshly spawned placeholder leaves not
	// yet present in this snapshot's w.Blocks so Layout never references a
	// block missing from Blocks.
	excluded := make(map[string]bool, len(floating))
	for addr := range floating {
		excluded[addr] = true
	}
	for _, addr := range ws.Tree.leaves(nil) {
		if _, ok := byAddr[addr]; !ok {
			excluded[addr] = true
		}
	}
	rw := backend.WindowInfo{
		WindowID: backend.Ptr(ids.Rex("window", w.Key)),
		Label:    backend.Optional(w.Label),
		Layers: []backend.LayerInfo{{
			LayerID: backend.Ptr(ids.Rex("layer", w.Key)),
			Kind:    "tiled",
			Bounds:  []float64{0, 0, 1, 1},
			Layout:  toLayout(ids, ws.Tree, [4]float64{0, 0, 1, 1}, w.Key+"/", excluded),
			Blocks:  tiledBlocks,
		}},
	}
	for _, f := range ws.Floats {
		rb, ok := byAddr[f.PaneID]
		if !ok {
			continue
		}
		bounds := []float64{f.Bounds[0], f.Bounds[1], f.Bounds[2], f.Bounds[3]}
		layer := backend.LayerInfo{
			LayerID: backend.Ptr(f.LayerID),
			Kind:    "floating",
			Bounds:  bounds,
			Layout:  &backend.Layout{Rect: bounds, BlockID: rb.BlockID},
			Blocks:  []backend.BlockInfo{rb},
		}
		if f.Minimized {
			layer.State = backend.Ptr("minimized")
		}
		rw.Layers = append(rw.Layers, layer)
	}
	if ws.Focused != "" {
		if rb, ok := byAddr[ws.Focused]; ok {
			rw.FocusedBlockID = rb.BlockID
		}
	}
	var tiledZoomID *string
	if ws.ZoomedAddr != "" && !floating[ws.ZoomedAddr] {
		if rb, ok := byAddr[ws.ZoomedAddr]; ok {
			tiledZoomID = rb.BlockID
			rw.TiledZoomedBlockID = tiledZoomID
		}
	}
	if ws.Focused != "" && floating[ws.Focused] {
		if ws.FloatZoomAddr == ws.Focused && !ws.isMinimizedFloat(ws.Focused) {
			if rb, ok := byAddr[ws.FloatZoomAddr]; ok {
				rw.ZoomedBlockID = rb.BlockID
			}
		}
	} else if tiledZoomID != nil {
		rw.ZoomedBlockID = tiledZoomID
	}
	return rw
}

// splitIDForPair returns the Rex split_id of the innermost split node separating
// leaves a and b in the rendered tiled tree (mirroring toRexNode's path rules).
func splitIDForPair(ids *backend.IDs, n *layoutNode, path string, excluded map[string]bool, a, b string) string {
	if n == nil || n.isLeaf() || treeAllFloating(n, excluded) {
		return ""
	}
	if treeAllFloating(n.Before, excluded) {
		return splitIDForPair(ids, n.After, path+"1", excluded, a, b)
	}
	if treeAllFloating(n.After, excluded) {
		return splitIDForPair(ids, n.Before, path+"0", excluded, a, b)
	}
	if id := splitIDForPair(ids, n.Before, path+"0", excluded, a, b); id != "" {
		return id
	}
	if id := splitIDForPair(ids, n.After, path+"1", excluded, a, b); id != "" {
		return id
	}
	if (n.Before.has(a) && n.After.has(b)) || (n.Before.has(b) && n.After.has(a)) {
		return ids.Rex("split", path)
	}
	return ""
}

// parentSplitID returns the Rex split_id of the parent split directly containing
// leaf addr (for reporting removed_split_id before pruning addr).
func parentSplitID(ids *backend.IDs, n *layoutNode, path string, excluded map[string]bool, addr string) string {
	if n == nil || n.isLeaf() || treeAllFloating(n, excluded) {
		return ""
	}
	if treeAllFloating(n.Before, excluded) {
		return parentSplitID(ids, n.After, path+"1", excluded, addr)
	}
	if treeAllFloating(n.After, excluded) {
		return parentSplitID(ids, n.Before, path+"0", excluded, addr)
	}
	if (n.Before.isLeaf() && n.Before.Addr == addr) || (n.After.isLeaf() && n.After.Addr == addr) {
		return ids.Rex("split", path)
	}
	if id := parentSplitID(ids, n.Before, path+"0", excluded, addr); id != "" {
		return id
	}
	return parentSplitID(ids, n.After, path+"1", excluded, addr)
}

func treeAllFloating(n *layoutNode, floating map[string]bool) bool {
	if n == nil {
		return true
	}
	if n.isLeaf() {
		return floating[n.Addr]
	}
	return treeAllFloating(n.Before, floating) && treeAllFloating(n.After, floating)
}

func toLayout(ids *backend.IDs, n *layoutNode, r [4]float64, path string, floating map[string]bool) *backend.Layout {
	if n == nil || treeAllFloating(n, floating) {
		return nil
	}
	rect := []float64{r[0], r[1], r[2], r[3]}
	if n.isLeaf() {
		return &backend.Layout{Rect: rect, BlockID: backend.Ptr(ids.Rex("block", n.Addr))}
	}
	if treeAllFloating(n.Before, floating) {
		return toLayout(ids, n.After, r, path+"1", floating)
	}
	if treeAllFloating(n.After, floating) {
		return toLayout(ids, n.Before, r, path+"0", floating)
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
		Rect: rect,
		Split: &backend.Split{
			SplitID:   backend.Ptr(ids.Rex("split", path)),
			Direction: dir,
			Ratio:     ratio,
			Before:    toLayout(ids, n.Before, r1, path+"0", floating),
			After:     toLayout(ids, n.After, r2, path+"1", floating),
		},
	}
}

// rects collects normalized [x, y, w, h] rects for tiled leaves in n.
func collectRects(n *layoutNode, r [4]float64, floating map[string]bool, out map[string][4]float64) {
	if n == nil || treeAllFloating(n, floating) {
		return
	}
	if n.isLeaf() {
		out[n.Addr] = r
		return
	}
	if treeAllFloating(n.Before, floating) {
		collectRects(n.After, r, floating, out)
		return
	}
	if treeAllFloating(n.After, floating) {
		collectRects(n.Before, r, floating, out)
		return
	}
	ratio := n.Ratio
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.5
	}
	x, y, w, h := r[0], r[1], r[2], r[3]
	if n.Direction == "horizontal" {
		collectRects(n.Before, [4]float64{x, y, w * ratio, h}, floating, out)
		collectRects(n.After, [4]float64{x + w*ratio, y, w * (1 - ratio), h}, floating, out)
	} else {
		collectRects(n.Before, [4]float64{x, y, w, h * ratio}, floating, out)
		collectRects(n.After, [4]float64{x, y + h*ratio, w, h * (1 - ratio)}, floating, out)
	}
}

// neighborInDirection picks the nearest tiled neighbor of src in dir (left,
// right, up, down), wrapping around to the far side when wrap is true.
func (ws *windowState) neighborInDirection(src, dir string, wrap bool) string {
	floating := make(map[string]bool, len(ws.Floats))
	for _, f := range ws.Floats {
		floating[f.PaneID] = true
	}
	rects := map[string][4]float64{}
	collectRects(ws.Tree, [4]float64{0, 0, 1, 1}, floating, rects)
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

// layoutDoc is persisted best-effort in hc's "herdrex" core document.
type layoutDoc struct {
	Windows      map[string]*windowState `json:"windows,omitempty"`
	Active       map[string]string       `json:"active,omitempty"`
	CustomLabels map[string]string       `json:"custom_labels,omitempty"`
	WantSessOrd  []string                `json:"want_sess_ord,omitempty"`
	WinOrd       map[string][]string     `json:"win_ord,omitempty"`
}
