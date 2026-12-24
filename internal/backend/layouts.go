package backend

import (
	"encoding/json"
	"math"
	"slices"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// LayoutOf reads the layout of a create request, a shell block when it is
// left out and not required, and checks the tree.
func LayoutOf(raw json.RawMessage, required bool) (P, error) {
	return LayoutWith(raw, required)
}

// LayoutWith is LayoutOf for a backend whose blocks may also be of the
// flavors named, beside the shell.
func LayoutWith(raw json.RawMessage, required bool, flavors ...string) (P, error) {
	if len(raw) == 0 || string(raw) == "null" {
		if required {
			return nil, badRequest("layout is required")
		}
		return P{"block": map[string]any{"flavor": rex.ShellFlavor}}, nil
	}
	var n P
	if err := json.Unmarshal(raw, &n); err != nil || n == nil {
		return nil, badRequest("layout must be an object")
	}
	if err := checkLayout(n, flavors); err != nil {
		return nil, err
	}
	return n, nil
}

// checkLayout checks a layout tree: block nodes may ask only for the shell
// flavor or one of flavors, and split nodes need a direction, a ratio inside
// (0, 1) and both sides.
func checkLayout(n P, flavors []string) error {
	if blk := n.Obj("block"); blk != nil {
		if f := blk.Str("flavor"); f != "" && f != rex.ShellFlavor && !slices.Contains(flavors, f) {
			return rex.NewError(rex.CodeNotFound, "no creator provides flavor "+f, 404)
		}
		return nil
	}
	sp := n.Obj("split")
	if sp == nil {
		return badRequest("layout node needs block or split")
	}
	if d := sp.Str("direction"); d != "horizontal" && d != "vertical" {
		return badRequest(`split direction must be "horizontal" or "vertical"`)
	}
	if r, ok := sp["ratio"].(float64); ok && (r <= 0 || r >= 1) {
		return badRequest("ratio must be between 0 and 1")
	}
	if sp.Obj("before") == nil || sp.Obj("after") == nil {
		return badRequest("split needs before and after")
	}
	if err := checkLayout(sp.Obj("before"), flavors); err != nil {
		return err
	}
	return checkLayout(sp.Obj("after"), flavors)
}

// FirstBlockNode is the block of a layout tree's first leaf.
func FirstBlockNode(n P) P {
	for n != nil && n.Obj("split") != nil {
		n = n.Obj("split").Obj("before")
	}
	if n == nil {
		return nil
	}
	return n.Obj("block")
}

// ParseBounds reads float bounds, as [x, y, w, h] or an object, as fractions
// of the window.
func ParseBounds(v any) ([4]float64, bool) {
	var b [4]float64
	switch x := v.(type) {
	case []any:
		if len(x) != 4 {
			return b, false
		}
		for i := range 4 {
			f, ok := x[i].(float64)
			if !ok {
				return b, false
			}
			b[i] = f
		}
		return validBounds(b)
	case map[string]any:
		px := P(x)
		b = [4]float64{px.Num("x"), px.Num("y"), px.Num("w"), px.Num("h")}
		if b[2] == 0 {
			b[2] = px.Num("width")
		}
		if b[3] == 0 {
			b[3] = px.Num("height")
		}
		return validBounds(b)
	}
	return b, false
}

// validBounds reports whether b lies inside the window, trimming rounding
// error past its edges.
func validBounds(b [4]float64) ([4]float64, bool) {
	for _, v := range b {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return b, false
		}
	}
	if b[0] < 0 || b[1] < 0 || b[2] <= 0 || b[3] <= 0 {
		return b, false
	}
	if b[0]+b[2] > 1+1e-9 || b[1]+b[3] > 1+1e-9 {
		return b, false
	}
	if b[0]+b[2] > 1 {
		b[2] = 1 - b[0]
	}
	if b[1]+b[3] > 1 {
		b[3] = 1 - b[1]
	}
	return b, true
}
