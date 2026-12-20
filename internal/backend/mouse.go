package backend

import (
	"fmt"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

func mouseCoords(p P) (col, row int) {
	var x, y float64
	if _, ok := p["x"]; ok {
		x = p.Num("x")
	} else if _, ok := p["column"]; ok {
		x = p.Num("column")
	} else if _, ok := p["col"]; ok {
		x = p.Num("col")
	}
	if _, ok := p["y"]; ok {
		y = p.Num("y")
	} else if _, ok := p["row"]; ok {
		y = p.Num("row")
	}
	return max(1, int(x)+1), max(1, int(y)+1)
}

func mouseModBits(mods string) int {
	var bits int
	if strings.Contains(mods, "shift") {
		bits |= 4
	}
	if strings.Contains(mods, "alt") {
		bits |= 8
	}
	if strings.Contains(mods, "ctrl") {
		bits |= 16
	}
	return bits
}

func motionDragButton(p P) (int, bool) {
	if m := p.Obj("buttons"); m != nil {
		for idx, name := range []string{"left", "middle", "right"} {
			if held, _ := m[name].(bool); held {
				return idx, true
			}
		}
	}
	if list, ok := p["buttons"].([]any); ok {
		for _, v := range list {
			switch s, _ := v.(string); s {
			case "left":
				return 0, true
			case "middle":
				return 1, true
			case "right":
				return 2, true
			}
		}
	}
	if s, ok := p["buttons"].(string); ok && s != "" {
		switch {
		case strings.Contains(s, "left"):
			return 0, true
		case strings.Contains(s, "middle"):
			return 1, true
		case strings.Contains(s, "right"):
			return 2, true
		}
	}
	switch p.Str("button") {
	case "left":
		return 0, true
	case "middle":
		return 1, true
	case "right":
		return 2, true
	}
	return 0, false
}

// EncodeMouseEvent encodes a Rex mouse event into SGR 1006 escape bytes.
func EncodeMouseEvent(p P) []byte {
	action := p.Str("action")
	col, row := mouseCoords(p)
	modBits := mouseModBits(p.Str("mods"))

	buttonName := p.Str("button")
	btn := -1
	isWheel := false
	switch buttonName {
	case "left":
		btn = 0
	case "middle":
		btn = 1
	case "right":
		btn = 2
	case "four", "wheel_up":
		btn, isWheel = 64, true
	case "five", "wheel_down":
		btn, isWheel = 65, true
	case "six", "wheel_left":
		btn, isWheel = 66, true
	case "seven", "wheel_right":
		btn, isWheel = 67, true
	case "":
		btn = 0
	}

	switch action {
	case "down", "press":
		if btn < 0 {
			return nil
		}
		return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", btn|modBits, col, row)
	case "up", "release":
		if btn < 0 || isWheel {
			return nil
		}
		return fmt.Appendf(nil, "\x1b[<%d;%d;%dm", btn|modBits, col, row)
	case "drag":
		if btn < 0 || isWheel {
			return nil
		}
		return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", btn|32|modBits, col, row)
	case "motion":
		if dragBtn, held := motionDragButton(p); held {
			return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", dragBtn|32|modBits, col, row)
		}
		return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", 35|modBits, col, row)
	case "move", "moved":
		return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", 35|modBits, col, row)
	default:
		return nil
	}
}

// EncodeWheelEvent encodes a Rex wheel event into SGR 1006 mouse wheel bytes.
func EncodeWheelEvent(p P) ([]byte, error) {
	switch mode := p.Str("delta_mode"); mode {
	case "", "pixel", "pixels", "line", "lines", "page", "pages":
	default:
		return nil, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("unknown wheel delta_mode %q", mode), 400)
	}
	dx := p.Num("delta_x")
	dy := p.Num("delta_y")
	if dx == 0 && dy == 0 {
		return nil, nil
	}
	col, row := mouseCoords(p)
	var btn int
	switch {
	case dy < 0:
		btn = 64 // wheel up
	case dy > 0:
		btn = 65 // wheel down
	case dx < 0:
		btn = 66 // wheel left
	default:
		btn = 67 // wheel right
	}
	btn |= mouseModBits(p.Str("mods"))
	return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", btn, col, row), nil
}
