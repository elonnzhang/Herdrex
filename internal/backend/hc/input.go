package hc

import (
	"bytes"
	"strconv"
	"strings"
)

// mouseModeTracker watches DECSET/DECRST sequences in terminal output to
// detect whether the program enabled mouse reporting (1000/1002/1003) or
// bracketed paste mode (2004), resetting tracked modes on RIS (\x1bc) and
// DECSTR (\x1b[!p).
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
							if code == 1000 || code == 1002 || code == 1003 || code == 2004 {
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
