package herdr

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Mouse and wheel block events, following the real server. When the
// program asked for mouse reports (Herdr says so with MouseCapture on a
// controlling terminal connection), events go to Herdr over that connection
// and Herdr encodes them. Otherwise a wheel moves the scrollback with
// pane.scroll, a left-button drag selects text and sends selection_copied,
// and other events are dropped. Without a controlling connection the bridge
// cannot tell whether the program wants reports and treats it as not.

func eventErr(kind, msg string) error {
	return rex.NewError("bad_request", fmt.Sprintf("netapi: decoding args for %q: decoding %s event payload: %s", "block.event", kind, msg), 400)
}

// numField reads an optional number, failing the way Go's JSON decoder does.
func numField(p backend.P, kind, typ, k string) (float64, error) {
	v, ok := p[k]
	if !ok || v == nil {
		return 0, nil
	}
	f, ok := v.(float64)
	if !ok {
		return 0, eventErr(kind, fmt.Sprintf("json: cannot unmarshal %s into Go struct field %s.%s of type float64", jsonKind(v), typ, k))
	}
	return f, nil
}

func jsonKind(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "number"
}

func mouseMods(s string) uint8 {
	var m uint8
	for x := range strings.SplitSeq(s, "+") {
		switch x {
		case "shift":
			m |= term.ModShift
		case "ctrl":
			m |= term.ModCtrl
		case "alt":
			m |= term.ModAlt
		case "super":
			m |= term.ModSuper
		}
	}
	return m
}

func cell(f float64) uint16 { return uint16(min(max(f, 0), math.MaxUint16)) }

var mouseButtons = map[string]uint8{"left": term.ButtonLeft, "right": term.ButtonRight, "middle": term.ButtonMiddle}

// Buttons four to seven are the wheel in xterm's numbering; the real server
// reports a press of four as a wheel-up. Releases of them report nothing.
var wheelButtons = map[string]term.MouseKind{
	"four":  term.ScrollUp,
	"five":  term.ScrollDown,
	"six":   term.ScrollLeft,
	"seven": term.ScrollRight,
}

// mouseEvent sends a press, release or motion to a program that asked for
// mouse reports. Herdr knows three buttons; events for the others are
// dropped. Otherwise a left-button drag selects text, as on the real server.
func (b *Backend) mouseEvent(ctx context.Context, c *rexsvr.Client, pane string, p backend.P) error {
	x, err := numField(p, "mouse", "MouseEvent", "x")
	if err != nil {
		return err
	}
	y, err := numField(p, "mouse", "MouseEvent", "y")
	if err != nil {
		return err
	}
	m := term.Mouse{Column: cell(x), Row: cell(y), Mods: mouseMods(p.Str("mods"))}
	button, known := mouseButtons[p.Str("button")]
	switch a := p.Str("action"); a {
	case "press", "release":
		m.Kind, m.Button = term.MouseDown, button
		if a == "release" {
			m.Kind = term.MouseUp
		} else if k, ok := wheelButtons[p.Str("button")]; ok {
			m.Kind, known = k, true
		}
	case "motion":
		m.Kind, known = term.MouseMoved, true
		for _, name := range []string{"left", "middle", "right"} {
			if held, _ := p.Obj("buttons")[name].(bool); held {
				m.Kind, m.Button = term.MouseDrag, mouseButtons[name]
				break
			}
		}
	default:
		return eventErr("mouse", fmt.Sprintf("unknown mouse action %q", a))
	}
	if !known {
		return nil
	}
	h := b.hub(pane)
	if h != nil && h.control && h.reportsMouse() {
		return h.conn.Mouse(m)
	}
	if m.Kind <= term.MouseDrag && m.Button == term.ButtonLeft {
		return b.selectDrag(ctx, c, pane, m)
	}
	return nil
}

type dragKey struct{ client, pane string }

type drag struct {
	anchor     [2]uint32 // absolute scrollback row, column
	lastMotion term.Mouse
}

// selectDrag follows a left-button drag and, on release, reads the selected
// text and sends selection_copied. Each end is placed against the viewport
// shown when it happened, so the release counts wherever the last motion
// was and however the pane scrolled in between. Like the real server, a drag
// forward includes both end cells and a drag backward leaves out the cell it
// started on; a click without motion selects nothing.
func (b *Backend) selectDrag(ctx context.Context, c *rexsvr.Client, pane string, m term.Mouse) error {
	key := dragKey{c.ID, pane}
	b.mu.Lock()
	d := b.drags[key]
	switch m.Kind {
	case term.MouseDrag:
		if d != nil {
			d.lastMotion = m
		}
		b.mu.Unlock()
		return nil
	case term.MouseUp:
		delete(b.drags, key)
	}
	b.mu.Unlock()
	if m.Kind == term.MouseUp && d == nil {
		return nil
	}
	top, err := b.viewTop(ctx, pane)
	if err != nil {
		return err
	}
	at := [2]uint32{top + uint32(m.Row), uint32(m.Column)}
	if m.Kind == term.MouseDown {
		b.mu.Lock()
		b.drags[key] = &drag{anchor: at}
		b.mu.Unlock()
		return nil
	}
	from, to := d.anchor, at
	if from == to {
		// On release at the anchor Rex keeps the last motion's selection.
		if d.lastMotion.Kind != term.MouseDrag {
			return nil
		}
		to = [2]uint32{top + uint32(d.lastMotion.Row), uint32(d.lastMotion.Column)}
	}
	var cols int
	if h := b.hub(pane); h != nil {
		cols = int(h.current().Cols)
	} else {
		cols, _ = b.paneSize(ctx, pane)
	}
	lastCol := uint32(max(cols-1, 0))
	if to[0] < from[0] || to[0] == from[0] && to[1] < from[1] {
		from, to = to, from
		if to[1] > 0 {
			to[1]--
		} else if to[0] > 0 {
			to = [2]uint32{to[0] - 1, lastCol}
		}
	}
	from[1], to[1] = min(from[1], lastCol), min(to[1], lastCol)
	var r struct {
		Text string `json:"text"`
	}
	if err := b.call(ctx, "pane.selection.read", map[string]any{
		"pane_id": pane,
		"anchor":  map[string]any{"row": from[0], "col": from[1]},
		"cursor":  map[string]any{"row": to[0], "col": to[1]},
	}, &r); err != nil {
		return nil // nothing selectable there
	}
	sid, ok := b.paneSession(pane)
	if !ok {
		return nil
	}
	blockID := b.IDs.Rex("block", pane)
	text := strings.ToValidUTF8(r.Text, "\uFFFD")
	ev := backend.SelectionCopied{Bytes: new(int64(len(text)))}
	if len(text) <= maxClipboardText {
		ev.Text = &text
	} else if id, ok := b.PutBlob(blockID, text); ok {
		ev.ID = new(int64(id))
	}
	backend.SendBlockEvent(c, sid, blockID, ev)
	return nil
}

// viewTop is the scrollback row shown at the top of the pane.
func (b *Backend) viewTop(ctx context.Context, pane string) (uint32, error) {
	s, err := b.scrollInfo(ctx, pane)
	if err != nil || s == nil {
		return 0, err
	}
	return uint32(max(s.Max-s.Offset, 0)), nil
}

type scrollInfo struct {
	Offset int `json:"offset_from_bottom"`
	Max    int `json:"max_offset_from_bottom"`
}

func (b *Backend) scrollInfo(ctx context.Context, pane string) (*scrollInfo, error) {
	var r struct {
		Pane struct {
			Scroll *scrollInfo `json:"scroll"`
		} `json:"pane"`
	}
	err := b.call(ctx, "pane.get", map[string]any{"pane_id": pane}, &r)
	return r.Pane.Scroll, err
}

// wheelEvent turns deltas into whole lines, keeping the remainder of pixel
// and fractional deltas for the next event.
func (b *Backend) wheelEvent(ctx context.Context, pane string, p backend.P) error {
	var d [4]float64
	for i, k := range []string{"delta_x", "delta_y", "x", "y"} {
		v, err := numField(p, "wheel", "WheelEvent", k)
		if err != nil {
			return err
		}
		d[i] = v
	}
	h := b.hub(pane)
	if h != nil && !h.control {
		h = nil
	}
	unit := 1.0
	switch mode := p.Str("delta_mode"); mode {
	case "line":
	case "", "pixel":
		unit = 16
		if h != nil {
			if c := h.current().CellHeightPx; c > 0 {
				unit = float64(c)
			}
		}
	case "page":
		rows := 24
		if h != nil && h.current().Rows > 0 {
			rows = int(h.current().Rows)
		}
		unit = 1 / float64(rows)
	default:
		return eventErr("wheel", fmt.Sprintf("unknown wheel delta mode %q", mode))
	}
	b.mu.Lock()
	acc := b.wheel[pane] + d[1]/unit
	lines := math.Trunc(acc)
	if h != nil && h.reportsMouse() && d[1] != 0 {
		// Like the real server, a program gets one report per wheel event,
		// however far it scrolls.
		lines = math.Copysign(1, d[1])
		acc = lines
	}
	b.wheel[pane] = acc - lines
	b.mu.Unlock()
	m := term.Mouse{Column: cell(d[2]), Row: cell(d[3]), Mods: mouseMods(p.Str("mods"))}
	if h == nil || !h.reportsMouse() {
		// Herdr would turn a wheel on the alternate screen into arrow keys;
		// the real server sends the program nothing, so only scroll back.
		if lines == 0 {
			return nil
		}
		return b.scrollBack(ctx, pane, int(lines))
	}
	if lines != 0 {
		m.Kind, m.Lines = term.ScrollDown, uint16(min(math.Abs(lines), math.MaxUint16))
		if lines < 0 {
			m.Kind = term.ScrollUp
		}
		if err := h.conn.Mouse(m); err != nil {
			return err
		}
	}
	if d[0] != 0 { // sideways only reaches programs that report the mouse
		m.Kind, m.Lines = term.ScrollRight, 1
		if d[0] < 0 {
			m.Kind = term.ScrollLeft
		}
		return h.conn.Mouse(m)
	}
	return nil
}

// scrollBack moves Herdr's scrollback by lines, down when positive.
func (b *Backend) scrollBack(ctx context.Context, pane string, lines int) error {
	s, err := b.scrollInfo(ctx, pane)
	if err != nil || s == nil {
		return err
	}
	off := min(max(s.Offset-lines, 0), s.Max)
	if off == s.Offset {
		return nil
	}
	b.mu.Lock()
	b.scrolled[pane] = off > 0
	b.mu.Unlock()
	return b.call(ctx, "pane.scroll", map[string]any{"pane_id": pane, "offset_from_bottom": off}, nil)
}

// unscroll returns a pane the wheel scrolled back to the bottom before input
// reaches it. Typing in Herdr does this itself; input through its API does
// not.
func (b *Backend) unscroll(ctx context.Context, pane string) {
	b.mu.Lock()
	up := b.scrolled[pane]
	delete(b.scrolled, pane)
	b.mu.Unlock()
	if up {
		b.call(ctx, "pane.scroll", map[string]any{"pane_id": pane, "offset_from_bottom": 0}, nil)
	}
}
