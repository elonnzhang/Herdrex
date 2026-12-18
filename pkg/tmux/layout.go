package tmux

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// LayoutCell is a node of a window's layout as a binary tree. A leaf has a
// PaneID. A split divides its cell in Direction ("horizontal" puts Before at
// the left, "vertical" at the top) at Ratio.
type LayoutCell struct {
	PaneID    string
	Direction string
	Ratio     float64
	Width     int
	Height    int
	Before    *LayoutCell
	After     *LayoutCell
}

// IsLeaf reports whether the cell holds a pane.
func (c *LayoutCell) IsLeaf() bool { return c != nil && c.Before == nil && c.After == nil }

type rawCell struct {
	w, h int
	pane string
	dir  string
	kids []*rawCell
}

// ParseLayout reads a window layout, either the JSON of tmux 3.8 or the
// classic "checksum,WxH,X,Y{...}" string.
func ParseLayout(s string) (*LayoutCell, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("tmux: empty layout")
	}
	var raw *rawCell
	var err error
	if strings.HasPrefix(s, "{") && strings.Contains(s, `"L"`) {
		raw, err = parseJSONLayout(s)
	} else {
		raw, err = parseClassicLayout(s)
	}
	if err != nil {
		return nil, err
	}
	return toBinary(raw), nil
}

func parseJSONLayout(s string) (*rawCell, error) {
	var doc struct {
		L map[string]json.RawMessage `json:"L"`
	}
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, fmt.Errorf("tmux: layout: %w", err)
	}
	return fromJSON(doc.L)
}

// fromJSON reads a cell. The keys are read case-sensitively: "i" is an index
// and "I" the pane.
func fromJSON(m map[string]json.RawMessage) (*rawCell, error) {
	var t, pane string
	var w, h int
	var kids []map[string]json.RawMessage
	for _, f := range []struct {
		key string
		to  any
	}{{"t", &t}, {"w", &w}, {"h", &h}, {"I", &pane}, {"c", &kids}} {
		if raw, ok := m[f.key]; ok {
			if err := json.Unmarshal(raw, f.to); err != nil {
				return nil, fmt.Errorf("tmux: layout key %q: %w", f.key, err)
			}
		}
	}
	r := &rawCell{w: w, h: h}
	switch t {
	case "p":
		if pane == "" {
			return nil, fmt.Errorf("tmux: layout leaf without a pane")
		}
		r.pane = pane
		return r, nil
	case "h":
		r.dir = "horizontal"
	case "v":
		r.dir = "vertical"
	default:
		return nil, fmt.Errorf("tmux: layout cell type %q", t)
	}
	if len(kids) < 2 {
		return nil, fmt.Errorf("tmux: layout split with %d children", len(kids))
	}
	for _, k := range kids {
		kr, err := fromJSON(k)
		if err != nil {
			return nil, err
		}
		r.kids = append(r.kids, kr)
	}
	return r, nil
}

func parseClassicLayout(s string) (*rawCell, error) {
	if len(s) > 5 && s[4] == ',' && isHex(s[:4]) {
		s = s[5:]
	}
	p := &classicParser{s: s}
	c, err := p.cell()
	if err != nil {
		return nil, err
	}
	if p.i != len(s) {
		return nil, fmt.Errorf("tmux: layout has trailing %q", s[p.i:])
	}
	return c, nil
}

func isHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return s != ""
}

type classicParser struct {
	s string
	i int
}

func (p *classicParser) num() (int, error) {
	start := p.i
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	if start == p.i {
		return 0, fmt.Errorf("tmux: layout: number expected at %d in %q", start, p.s)
	}
	return strconv.Atoi(p.s[start:p.i])
}

func (p *classicParser) expect(c byte) error {
	if p.i >= len(p.s) || p.s[p.i] != c {
		return fmt.Errorf("tmux: layout: %q expected at %d in %q", c, p.i, p.s)
	}
	p.i++
	return nil
}

func (p *classicParser) cell() (*rawCell, error) {
	w, err := p.num()
	if err != nil {
		return nil, err
	}
	if err := p.expect('x'); err != nil {
		return nil, err
	}
	h, err := p.num()
	if err != nil {
		return nil, err
	}
	for range 2 { // x, y
		if err := p.expect(','); err != nil {
			return nil, err
		}
		if _, err := p.num(); err != nil {
			return nil, err
		}
	}
	c := &rawCell{w: w, h: h}
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("tmux: layout ends inside a cell")
	}
	var closer byte
	switch p.s[p.i] {
	case ',':
		p.i++
		id, err := p.num()
		if err != nil {
			return nil, err
		}
		c.pane = "%" + strconv.Itoa(id)
		return c, nil
	case '{':
		c.dir, closer = "horizontal", '}'
	case '[':
		c.dir, closer = "vertical", ']'
	default:
		return nil, fmt.Errorf("tmux: layout: unexpected %q at %d in %q", p.s[p.i], p.i, p.s)
	}
	p.i++
	for {
		k, err := p.cell()
		if err != nil {
			return nil, err
		}
		c.kids = append(c.kids, k)
		if p.i >= len(p.s) {
			return nil, fmt.Errorf("tmux: layout ends inside a split")
		}
		if p.s[p.i] == ',' {
			p.i++
			continue
		}
		if err := p.expect(closer); err != nil {
			return nil, err
		}
		break
	}
	if len(c.kids) < 2 {
		return nil, fmt.Errorf("tmux: layout split with %d children", len(c.kids))
	}
	return c, nil
}

func (c *rawCell) dim(dir string) int {
	if dir == "horizontal" {
		return c.w
	}
	return c.h
}

func toBinary(c *rawCell) *LayoutCell {
	if c.pane != "" {
		return &LayoutCell{PaneID: c.pane, Width: c.w, Height: c.h}
	}
	return nest(c, c.kids, c.w, c.h)
}

// nest turns the children kids of c into right-nested binary splits.
func nest(c *rawCell, kids []*rawCell, w, h int) *LayoutCell {
	if len(kids) == 1 {
		return toBinary(kids[0])
	}
	span := len(kids) - 1
	for _, k := range kids {
		span += k.dim(c.dir)
	}
	if c.dir == "horizontal" {
		w = span
	} else {
		h = span
	}
	d0 := max(kids[0].dim(c.dir), 1)
	rest := len(kids) - 2 // the separators between the others
	for _, k := range kids[1:] {
		rest += k.dim(c.dir)
	}
	rest = max(rest, 1)
	ratio := min(max(float64(d0)/float64(d0+rest), 0.05), 0.95)
	return &LayoutCell{
		Direction: c.dir,
		Ratio:     ratio,
		Width:     w,
		Height:    h,
		Before:    toBinary(kids[0]),
		After:     nest(c, kids[1:], w, h),
	}
}

// PaneSizes reads the size of each pane of a layout; none when it does not
// parse.
func PaneSizes(layout string) map[string][2]int {
	out := map[string][2]int{}
	c, err := ParseLayout(layout)
	if err != nil {
		return out
	}
	var walk func(*LayoutCell)
	walk = func(c *LayoutCell) {
		switch {
		case c == nil:
		case c.IsLeaf():
			out[c.PaneID] = [2]int{c.Width, c.Height}
		default:
			walk(c.Before)
			walk(c.After)
		}
	}
	walk(c)
	return out
}

// Leaves lists the pane IDs of the tree, left to right.
func (c *LayoutCell) Leaves(out []string) []string {
	if c == nil {
		return out
	}
	if c.IsLeaf() {
		return append(out, c.PaneID)
	}
	return c.After.Leaves(c.Before.Leaves(out))
}
