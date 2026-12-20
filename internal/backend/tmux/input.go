package tmux

import (
	"bytes"
	"strconv"
	"strings"
)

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

// encode turns an SGR mouse report, as backend.EncodeMouseEvent and
// EncodeWheelEvent write them, into what the mode asks for: nothing when it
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
