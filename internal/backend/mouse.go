package backend

import (
	"bytes"
	"fmt"
	"strconv"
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

// MouseModes watches DECSET/DECRST sequences in terminal output for the
// mouse reporting a program enabled (1000/1002/1003, and SGR coordinates with
// 1006) and bracketed paste mode (2004), and resets them on RIS (\x1bc) and
// DECSTR (\x1b[!p). As in native Rex, the mouse level set last decides, and
// resetting any of the three turns reporting off.
type MouseModes struct {
	tail  []byte
	modes map[int]bool
}

// Enabled reports whether the program asked for mouse reports.
func (m *MouseModes) Enabled() bool {
	return m.modes[1000] || m.modes[1002] || m.modes[1003]
}

// PasteEnabled reports whether the program asked for bracketed paste.
func (m *MouseModes) PasteEnabled() bool {
	return m.modes[2004]
}

// Mode is the mouse reporting the program asked for.
func (m *MouseModes) Mode() MouseMode {
	return MouseModeOf(m.Enabled(), m.modes[1002], m.modes[1003], m.modes[1006])
}

// MouseMode is the mouse reporting a pane's program asked for.
type MouseMode struct {
	Level int  // 0 none, else the highest of 1000, 1002 and 1003
	SGR   bool // 1006
}

// MouseModeOf is the mode of a terminal whose flags say whether any mouse
// level, button events (1002), all motion (1003) and SGR (1006) are on.
func MouseModeOf(anyMouse, button, all, sgr bool) MouseMode {
	m := MouseMode{SGR: sgr}
	switch {
	case all:
		m.Level = 1003
	case button:
		m.Level = 1002
	case anyMouse:
		m.Level = 1000
	}
	return m
}

// Encode turns an SGR mouse report, as EncodeMouseEvent and
// EncodeWheelEvent write them, into what the mode asks for: nothing when it
// reports no such event, as motion without 1002 or 1003, and the X10 form
// of 1000 without 1006, which cannot hold a cell past 223.
func (m MouseMode) Encode(seq []byte) []byte {
	if m.Level == 0 || len(seq) == 0 {
		return nil
	}
	body, ok := bytes.CutPrefix(seq, []byte("\x1b[<"))
	if !ok || len(body) < 2 {
		return nil
	}
	final := body[len(body)-1]
	parts := strings.Split(string(body[:len(body)-1]), ";")
	if (final != 'M' && final != 'm') || len(parts) != 3 {
		return nil
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return nil
		}
		n[i] = v
	}
	btn, col, row := n[0], n[1], n[2]
	if btn&32 != 0 && btn&64 == 0 { // motion
		hover := btn&3 == 3
		if m.Level == 1000 || (hover && m.Level != 1003) {
			return nil
		}
	}
	if m.SGR {
		return seq
	}
	if final == 'm' { // X10 reports a release without its button
		btn = btn&^3 | 3
	}
	if col > 223 || row > 223 || btn+32 > 255 {
		return nil
	}
	return []byte{'\x1b', '[', 'M', byte(btn + 32), byte(col + 32), byte(row + 32)}
}

// Feed reads the next output of the program.
func (m *MouseModes) Feed(data []byte) {
	if m.modes == nil {
		m.modes = map[int]bool{}
	}
	buf := append(m.tail, data...)
	m.tail = nil
	for i := 0; i < len(buf); {
		idx := bytes.IndexByte(buf[i:], '\x1b')
		if idx < 0 {
			break
		}
		start := i + idx
		if start+1 >= len(buf) {
			m.tail = []byte{'\x1b'}
			break
		}
		switch buf[start+1] {
		case 'c':
			// RIS (full terminal reset)
			clear(m.modes)
			i = start + 2
			continue
		case '[':
			if start+2 >= len(buf) {
				m.tail = []byte("\x1b[")
				i = len(buf)
				continue
			}
			switch buf[start+2] {
			case '!':
				if start+3 >= len(buf) {
					m.tail = []byte("\x1b[!")
					i = len(buf)
					continue
				}
				if buf[start+3] == 'p' {
					// DECSTR (soft terminal reset)
					clear(m.modes)
					i = start + 4
					continue
				}
				i = start + 2
			case '?':
				j := start + 3
				for j < len(buf) && ((buf[j] >= '0' && buf[j] <= '9') || buf[j] == ';') {
					j++
				}
				if j >= len(buf) {
					if len(buf)-start < 32 {
						m.tail = bytes.Clone(buf[start:])
					}
					i = len(buf)
					continue
				}
				if buf[j] == 'h' || buf[j] == 'l' {
					on := buf[j] == 'h'
					for part := range strings.SplitSeq(string(buf[start+3:j]), ";") {
						if code, err := strconv.Atoi(part); err == nil {
							switch code {
							case 1000, 1002, 1003:
								// As in native Rex and tmux, any of them clears every level first.
								m.modes[1000], m.modes[1002], m.modes[1003] = false, false, false
								m.modes[code] = on
							case 1006, 2004:
								m.modes[code] = on
							}
						}
					}
				}
				i = j + 1
			default:
				i = start + 2
			}
		default:
			i = start + 1
		}
	}
}

// Seed sets the modes a terminal already had when the bridge first saw it.
func (m *MouseModes) Seed(anyMouse, button, all, sgr, paste bool) {
	if m.modes == nil {
		m.modes = map[int]bool{}
	}
	if sgr {
		m.modes[1006] = true
	}
	switch {
	case all:
		m.modes[1003] = true
	case button:
		m.modes[1002] = true
	case anyMouse:
		m.modes[1000] = true
	}
	if paste {
		m.modes[2004] = true
	}
}
