package e2e

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// nSession is a session as the multiplexer itself reports it, read through
// its own command line, cut down to what Rex shows. The tmux and hc tests
// fill it in; agreeWith checks a Rex session against it.
type nSession struct {
	Label     string
	ActiveWin string // window key, "" when the multiplexer has no active window
	Windows   []nWindow
}

type nWindow struct {
	Key     string // what the backend names the window by
	Label   string
	Focused string // pane id, "" when not known
	Zoomed  bool
	Width   float64 // cells; 0 when the multiplexer has no geometry
	Height  float64
	Panes   []nPane
}

type nPane struct {
	ID         string
	Label      string // "" when it has no label of its own to check
	X, Y, W, H float64
}

// agreeWith reports how the Rex session sid differs from n: its label, its
// windows and their labels, the active window, each window's blocks, their
// labels and, when n has geometry, their rects, and focus and zoom. Rects
// may differ by a cell and a half: Rex has no pane borders.
func (e *env) agreeWith(t *testing.T, sid string, n nSession) error {
	t.Helper()
	v := e.view(t, sid)
	if v.Label != n.Label {
		return fmt.Errorf("session label %q, native %q", v.Label, n.Label)
	}
	if len(v.Windows) != len(n.Windows) {
		return fmt.Errorf("%d windows, %d native", len(v.Windows), len(n.Windows))
	}
	windows := map[string]rex.Window{}
	for _, w := range v.Windows {
		windows[w.WindowID] = w
	}
	for _, nw := range n.Windows {
		wid := e.ids.Rex("window", nw.Key)
		w, ok := windows[wid]
		if !ok {
			return fmt.Errorf("native window %q has no Rex window", nw.Key)
		}
		if w.Label != nw.Label {
			return fmt.Errorf("window label %q, native %q label %q", w.Label, nw.Key, nw.Label)
		}
		if err := e.sameBlocks(w, nw); err != nil {
			return fmt.Errorf("window %q: %w", nw.Key, err)
		}
	}
	if n.ActiveWin != "" {
		if want := e.ids.Rex("window", n.ActiveWin); deref(v.ActiveWindowID) != want {
			return fmt.Errorf("active window %s, native %s", deref(v.ActiveWindowID), n.ActiveWin)
		}
	}
	return nil
}

func (e *env) sameBlocks(w rex.Window, nw nWindow) error {
	if len(w.Layers) == 0 {
		return fmt.Errorf("no layers")
	}
	rects := map[string][4]float64{}
	var walk func(n *rex.Node)
	walk = func(n *rex.Node) {
		if n == nil {
			return
		}
		if n.Split == nil {
			rects[n.BlockID] = n.Rect
			return
		}
		walk(n.Split.Before)
		walk(n.Split.After)
	}
	walk(w.Layers[0].Layout)
	labels := map[string]string{}
	for _, b := range w.Layers[0].Blocks {
		labels[b.BlockID] = b.Label
	}
	var got, want []string
	for id := range rects {
		got = append(got, id)
	}
	for _, p := range nw.Panes {
		want = append(want, e.ids.Rex("block", p.ID))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("blocks %v, native panes %v", got, want)
	}
	for _, p := range nw.Panes {
		id := e.ids.Rex("block", p.ID)
		if p.Label != "" && labels[id] != p.Label {
			return fmt.Errorf("block label %q, native %s label %q", labels[id], p.ID, p.Label)
		}
		if nw.Width == 0 || nw.Zoomed {
			continue
		}
		r := rects[id]
		nr := [4]float64{p.X / nw.Width, p.Y / nw.Height, p.W / nw.Width, p.H / nw.Height}
		tol := [4]float64{1.5 / nw.Width, 1.5 / nw.Height, 1.5 / nw.Width, 1.5 / nw.Height}
		for i := range r {
			if math.Abs(r[i]-nr[i]) > tol[i] {
				return fmt.Errorf("pane %s: rect %.3f, native %.3f", p.ID, r, nr)
			}
		}
	}
	if nw.Focused != "" {
		if f := e.ids.Rex("block", nw.Focused); deref(w.FocusedBlockID) != f {
			return fmt.Errorf("focused block %s, native %s", deref(w.FocusedBlockID), nw.Focused)
		}
	}
	zoomed := deref(w.ZoomedBlockID)
	if (zoomed != "") != nw.Zoomed {
		return fmt.Errorf("zoomed block %q, native zoomed %v", zoomed, nw.Zoomed)
	}
	return nil
}

// rectOfBlock is a block's rect in a Rex window's tiled layer.
func rectOfBlock(w rex.Window, block string) ([4]float64, bool) {
	var out [4]float64
	found := false
	var walk func(n *rex.Node)
	walk = func(n *rex.Node) {
		if n == nil || found {
			return
		}
		if n.Split == nil {
			if n.BlockID == block {
				out, found = n.Rect, true
			}
			return
		}
		walk(n.Split.Before)
		walk(n.Split.After)
	}
	if len(w.Layers) > 0 {
		walk(w.Layers[0].Layout)
	}
	return out, found
}
