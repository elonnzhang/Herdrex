package tmux

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// sanitizePasteText strips ESC (0x1b) and all C1 control runes/bytes
// (0x80..0x9f / U+0080..U+009F) in a single pass so pasted text cannot inject
// terminal escape sequences or break out of bracketed paste.
func sanitizePasteText(text string) string {
	var sb strings.Builder
	sb.Grow(len(text))
	for i := 0; i < len(text); {
		b := text[i]
		if b == '\x1b' || b == '\x00' {
			i++
			continue
		}
		if b < utf8.RuneSelf {
			sb.WriteByte(b)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			if b >= 0x80 && b <= 0x9f {
				i++
				continue
			}
			sb.WriteByte(b)
			i++
			continue
		}
		if r >= 0x80 && r <= 0x9f {
			i += size
			continue
		}
		sb.WriteString(text[i : i+size])
		i += size
	}
	return sb.String()
}

// encodePasteFor encodes pasted text for a terminal whose DECSET 2004 state
// is bracketed.
func encodePasteFor(text string, bracketed bool) []byte {
	safe := sanitizePasteText(text)
	if bracketed {
		return []byte(pasteStart + safe + pasteEnd)
	}
	return []byte(safe)
}

// encodeRexKey converts a Rex key event object into raw VT/xterm bytes to send
// immediately straight to the pane (0 ms latency, bypassing terminal.keys).
func encodeRexKey(k P) []byte {
	if composing, _ := k["composing"].(bool); composing || k.str("action") == "release" {
		return nil
	}
	mods := map[string]bool{}
	for m := range strings.SplitSeq(k.str("mods"), "+") {
		if m != "" {
			mods[m] = true
		}
	}
	if mods["super"] {
		return nil
	}
	for m := range strings.SplitSeq(k.str("consumed_mods"), "+") {
		if m == "ctrl" || m == "alt" {
			delete(mods, m)
		}
	}
	name := k.str("key")
	text := k.str("text")
	hasCtrl, hasAlt, hasShift := mods["ctrl"], mods["alt"], mods["shift"]

	// Standard xterm modifier parameter: 1 + shift(1) + alt(2) + ctrl(4).
	modParam := 1
	if hasShift {
		modParam += 1
	}
	if hasAlt {
		modParam += 2
	}
	if hasCtrl {
		modParam += 4
	}

	csiLetter := func(final byte) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[1;%d%c", modParam, final)
		}
		return []byte{'\x1b', '[', final}
	}
	csiTilde := func(num int) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[%d;%d~", num, modParam)
		}
		return fmt.Appendf(nil, "\x1b[%d~", num)
	}
	ss3OrCSI := func(final byte) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[1;%d%c", modParam, final)
		}
		return []byte{'\x1b', 'O', final}
	}

	// Handle named special keys before plain text so chords like Shift+Tab
	// with non-empty text (e.g. "\t") still emit CSI Z rather than raw text.
	switch name {
	case "enter", "numpad_enter":
		if hasAlt {
			return []byte("\x1b\r")
		}
		return []byte("\r")
	case "tab":
		if hasShift {
			return []byte("\x1b[Z")
		}
		if hasAlt {
			return []byte("\x1b\t")
		}
		return []byte("\t")
	case "backspace":
		if hasAlt {
			return []byte("\x1b\x7f")
		}
		if hasCtrl {
			return []byte("\x08")
		}
		return []byte("\x7f")
	case "escape":
		return []byte("\x1b")
	case "space":
		if hasCtrl {
			return []byte{0}
		}
		if hasAlt {
			return []byte("\x1b ")
		}
		return []byte(" ")
	case "arrow_up":
		return csiLetter('A')
	case "arrow_down":
		return csiLetter('B')
	case "arrow_right":
		return csiLetter('C')
	case "arrow_left":
		return csiLetter('D')
	case "home":
		return csiLetter('H')
	case "end":
		return csiLetter('F')
	case "insert":
		return csiTilde(2)
	case "delete":
		return csiTilde(3)
	case "page_up":
		return csiTilde(5)
	case "page_down":
		return csiTilde(6)
	case "f1":
		return ss3OrCSI('P')
	case "f2":
		return ss3OrCSI('Q')
	case "f3":
		return ss3OrCSI('R')
	case "f4":
		return ss3OrCSI('S')
	case "f5":
		return csiTilde(15)
	case "f6":
		return csiTilde(17)
	case "f7":
		return csiTilde(18)
	case "f8":
		return csiTilde(19)
	case "f9":
		return csiTilde(20)
	case "f10":
		return csiTilde(21)
	case "f11":
		return csiTilde(23)
	case "f12":
		return csiTilde(24)
	}

	// Plain UTF-8 text when no ctrl/alt chord is held.
	if text != "" && !hasCtrl && !hasAlt {
		return []byte(text)
	}

	// Single character with Ctrl and/or Alt.
	var r rune
	if cp := int(k.num("unshifted_codepoint")); cp > 0 {
		r = rune(cp)
	} else if len(text) == 1 {
		r = rune(text[0])
	} else if strings.HasPrefix(name, "key_") && len(name) == 5 {
		r = rune(name[4])
	} else if strings.HasPrefix(name, "digit_") && len(name) == 7 {
		r = rune(name[6])
	}
	if r == 0 {
		return nil
	}
	var out []byte
	if hasAlt {
		out = append(out, '\x1b')
	}
	if hasCtrl {
		if r >= 'a' && r <= 'z' {
			out = append(out, byte(r-'a'+1))
			return out
		}
		if r >= 'A' && r <= 'Z' {
			out = append(out, byte(r-'A'+1))
			return out
		}
		switch r {
		case '[', '3':
			out = append(out, 0x1b)
		case '\\', '4':
			out = append(out, 0x1c)
		case ']', '5':
			out = append(out, 0x1d)
		case '^', '6':
			out = append(out, 0x1e)
		case '_', '7', '/':
			out = append(out, 0x1f)
		case ' ', '2', '@':
			out = append(out, 0x00)
		default:
			out = append(out, string(r)...)
		}
		return out
	}
	if text != "" {
		out = append(out, text...)
	} else {
		out = append(out, string(r)...)
	}
	return out
}

// encodeKeyChord converts a Rex key chord string (such as "ctrl+b", "alt+x",
// "escape", "arrow_up", "delete", "ctrl++") into raw VT/xterm bytes.
func encodeKeyChord(chord string) []byte {
	chord = strings.TrimSpace(chord)
	if chord == "" {
		return nil
	}
	var rawParts []string
	var keyToken string
	switch {
	case chord == "+":
		keyToken = "+"
	case strings.HasSuffix(chord, "++"):
		rawParts = strings.Split(chord[:len(chord)-2], "+")
		keyToken = "+"
	default:
		parts := strings.Split(chord, "+")
		rawParts = parts[:len(parts)-1]
		keyToken = parts[len(parts)-1]
	}
	mods := map[string]bool{}
	for _, m := range rawParts {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "ctrl", "control":
			mods["ctrl"] = true
		case "alt", "opt", "option":
			mods["alt"] = true
		case "shift":
			mods["shift"] = true
		case "super", "cmd", "meta":
			mods["super"] = true
		}
	}
	if mods["super"] {
		return nil
	}
	trimmed := strings.TrimSpace(keyToken)
	name := strings.ToLower(trimmed)
	if name == "" {
		return nil
	}
	switch name {
	case "esc":
		name = "escape"
	case "return":
		name = "enter"
	case "bs":
		name = "backspace"
	case "del":
		name = "delete"
	case "up":
		name = "arrow_up"
	case "down":
		name = "arrow_down"
	case "left":
		name = "arrow_left"
	case "right":
		name = "arrow_right"
	}
	var modList []string
	for _, m := range []string{"ctrl", "alt", "shift"} {
		if mods[m] {
			modList = append(modList, m)
		}
	}
	k := P{
		"key":  name,
		"mods": strings.Join(modList, "+"),
	}
	if utf8.RuneCountInString(trimmed) == 1 {
		r, _ := utf8.DecodeRuneInString(trimmed)
		text := trimmed
		if mods["shift"] && r >= 'a' && r <= 'z' {
			text = strings.ToUpper(trimmed)
		}
		k["text"] = text
		k["unshifted_codepoint"] = float64(r)
	} else if strings.HasPrefix(name, "key_") && len(name) == 5 && mods["shift"] {
		k["text"] = strings.ToUpper(name[4:])
	}
	return encodeRexKey(k)
}

func mouseCoords(p P) (col, row int) {
	var x, y float64
	if _, ok := p["x"]; ok {
		x = p.num("x")
	} else if _, ok := p["column"]; ok {
		x = p.num("column")
	} else if _, ok := p["col"]; ok {
		x = p.num("col")
	}
	if _, ok := p["y"]; ok {
		y = p.num("y")
	} else if _, ok := p["row"]; ok {
		y = p.num("row")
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
	if m := p.obj("buttons"); m != nil {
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
	switch p.str("button") {
	case "left":
		return 0, true
	case "middle":
		return 1, true
	case "right":
		return 2, true
	}
	return 0, false
}

// encodeMouseEvent encodes a Rex mouse event into SGR 1006 escape bytes.
func encodeMouseEvent(p P) []byte {
	action := p.str("action")
	col, row := mouseCoords(p)
	modBits := mouseModBits(p.str("mods"))

	buttonName := p.str("button")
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

// encodeWheelEvent encodes a Rex wheel event into SGR 1006 mouse wheel bytes.
func encodeWheelEvent(p P) ([]byte, error) {
	switch mode := p.str("delta_mode"); mode {
	case "", "pixel", "pixels", "line", "lines", "page", "pages":
	default:
		return nil, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("unknown wheel delta_mode %q", mode), 400)
	}
	dx := p.num("delta_x")
	dy := p.num("delta_y")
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
	btn |= mouseModBits(p.str("mods"))
	return fmt.Appendf(nil, "\x1b[<%d;%d;%dM", btn, col, row), nil
}

// mouseModeTracker watches DECSET/DECRST sequences in terminal output to
// detect the mouse reporting the program enabled (1000/1002/1003, and SGR
// coordinates with 1006) and bracketed paste mode (2004), resetting tracked
// modes on RIS (\x1bc) and DECSTR (\x1b[!p).
type mouseModeTracker struct {
	tail  []byte
	modes map[int]bool
}

func (m *mouseModeTracker) enabled() bool {
	return m.modes[1000] || m.modes[1002] || m.modes[1003]
}

func (m *mouseModeTracker) pasteEnabled() bool {
	return m.modes[2004]
}

func (m *mouseModeTracker) mode() mouseMode {
	return modeOf(m.enabled(), m.modes[1002], m.modes[1003], m.modes[1006])
}

// mouseMode is the mouse reporting a pane's program asked for.
type mouseMode struct {
	level int  // 0 none, else the highest of 1000, 1002 and 1003
	sgr   bool // 1006
}

func modeOf(anyMouse, button, all, sgr bool) mouseMode {
	m := mouseMode{sgr: sgr}
	switch {
	case all:
		m.level = 1003
	case button:
		m.level = 1002
	case anyMouse:
		m.level = 1000
	}
	return m
}

// encode turns an SGR mouse report, as encodeMouseEvent and
// encodeWheelEvent write them, into what the mode asks for: nothing when it
// reports no such event, as motion without 1002 or 1003, and the X10 form
// of 1000 without 1006, which cannot hold a cell past 223.
func (m mouseMode) encode(seq []byte) []byte {
	if m.level == 0 || len(seq) == 0 {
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
		if m.level == 1000 || (hover && m.level != 1003) {
			return nil
		}
	}
	if m.sgr {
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

func (m *mouseModeTracker) feed(data []byte) (changed bool, enabled bool) {
	if m.modes == nil {
		m.modes = map[int]bool{}
	}
	before := m.enabled()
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
								// As in tmux, either clears every mouse level first.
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
	after := m.enabled()
	return before != after, after
}

// seed sets the modes a pane already had when the bridge first saw it.
func (m *mouseModeTracker) seed(anyMouse, button, all, sgr, paste bool) {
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

// osc7501Parser picks the payloads of the OSC 7501 sequences (ESC ] 7501 ;
// payload BEL or ST) that programs report their status and query the
// terminal with out of a stream of output. programstatus.Parse reads them.
type osc7501Parser struct{ buf []byte }

// maxOSC7501 is the longest payload kept: a report with a msg of
// programstatus.MaxMessageBytes and a title of MaxTitleBytes, in base64, and
// its other fields.
const maxOSC7501 = 4096

func (p *osc7501Parser) feed(data []byte) []string {
	const start = "\x1b]7501;"
	p.buf = append(p.buf, data...)
	var out []string
	for {
		i := bytes.Index(p.buf, []byte(start))
		if i < 0 {
			// Keep what may be the start of a sequence.
			keep := 0
			for n := min(len(start)-1, len(p.buf)); n > 0; n-- {
				if bytes.HasPrefix([]byte(start), p.buf[len(p.buf)-n:]) {
					keep = n
					break
				}
			}
			p.buf = append(p.buf[:0], p.buf[len(p.buf)-keep:]...)
			return out
		}
		rest := p.buf[i+len(start):]
		j := bytes.IndexAny(rest, "\x07\x1b")
		if j < 0 {
			if len(rest) > maxOSC7501 {
				p.buf = p.buf[:0]
			} else {
				p.buf = append(p.buf[:0], p.buf[i:]...)
			}
			return out
		}
		used := j + 1
		if rest[j] == 0x1b {
			if j+1 >= len(rest) {
				p.buf = append(p.buf[:0], p.buf[i:]...)
				return out
			}
			if rest[j+1] != '\\' {
				p.buf = append(p.buf[:0], rest[j:]...)
				continue
			}
			used = j + 2
		}
		if j <= maxOSC7501 {
			out = append(out, string(rest[:j]))
		}
		p.buf = append(p.buf[:0], rest[used:]...)
	}
}

// P is a JSON object with typed accessors, for the payloads of events whose
// shape Rex leaves open.
type P map[string]any

func (p P) str(k string) string  { s, _ := p[k].(string); return s }
func (p P) num(k string) float64 { f, _ := p[k].(float64); return f }
func (p P) obj(k string) P       { m, _ := p[k].(map[string]any); return P(m) }

// payloadOf reads an event payload as an object.
func payloadOf(raw []byte) P {
	var p P
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}
