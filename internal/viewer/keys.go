package viewer

import "unicode/utf8"

// csiKeys are the keys of CSI sequences by their final byte, and of
// "CSI n ~" sequences by n.
var (
	csiKeys   = map[byte]string{'A': "up", 'B': "down", 'C': "right", 'D': "left", 'H': "home", 'F': "end", 'Z': "shift+tab"}
	tildeKeys = map[string]string{"1": "home", "4": "end", "5": "page_up", "6": "page_down", "7": "home", "8": "end", "3": "delete"}
)

// decodeKeys splits terminal input into key names, as Key takes them, and
// returns the bytes of an escape sequence cut off at the end. A lone escape
// at the end is returned too: the caller decides, after a short wait,
// whether it was the escape key.
func decodeKeys(b []byte) (keys []string, rest []byte) {
	for len(b) > 0 {
		c := b[0]
		switch {
		case c == 0x1b:
			if len(b) == 1 {
				return keys, b
			}
			if b[1] == '[' || b[1] == 'O' {
				end := 2
				for end < len(b) && (b[end] < 0x40 || b[end] > 0x7e) {
					end++
				}
				if end == len(b) {
					return keys, b
				}
				params, final := string(b[2:end]), b[end]
				b = b[end+1:]
				if final == '~' {
					if k, ok := tildeKeys[params]; ok {
						keys = append(keys, k)
					}
				} else if k, ok := csiKeys[final]; ok {
					keys = append(keys, k)
				}
				continue
			}
			keys = append(keys, "escape")
			b = b[1:]
		case c == '\r' || c == '\n':
			keys = append(keys, "enter")
			b = b[1:]
		case c == '\t':
			keys = append(keys, "tab")
			b = b[1:]
		case c == 0x7f || c == 0x08:
			keys = append(keys, "backspace")
			b = b[1:]
		case c == ' ':
			keys = append(keys, "space")
			b = b[1:]
		case c == 0x03:
			keys = append(keys, "ctrl+c")
			b = b[1:]
		case c == 0x02:
			keys = append(keys, "ctrl+b")
			b = b[1:]
		case c == 0x04:
			keys = append(keys, "ctrl+d")
			b = b[1:]
		case c == 0x06:
			keys = append(keys, "ctrl+f")
			b = b[1:]
		case c == 0x15:
			keys = append(keys, "ctrl+u")
			b = b[1:]
		case c < 0x20:
			b = b[1:]
		default:
			if !utf8.FullRune(b) {
				return keys, b
			}
			r, size := utf8.DecodeRune(b)
			keys = append(keys, string(r))
			b = b[size:]
		}
	}
	return keys, nil
}
