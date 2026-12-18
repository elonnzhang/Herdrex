package tmux

import "strings"

// UnescapeOctal decodes the \ooo escapes of control mode output. Everything
// else, including spaces, is kept as it is.
func UnescapeOctal(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+3 < len(s) && isOct(s[i+1]) && isOct(s[i+2]) && isOct(s[i+3]) {
			out = append(out, (s[i+1]-'0')*64+(s[i+2]-'0')*8+(s[i+3]-'0'))
			i += 3
			continue
		}
		out = append(out, c)
	}
	return out
}

func isOct(c byte) bool { return c >= '0' && c <= '7' }

// ParseOutputNotification reads a %output or %extended-output line.
func ParseOutputNotification(line string) (paneID string, data []byte, ok bool) {
	if rest, found := strings.CutPrefix(line, "%output "); found {
		id, enc, found := strings.Cut(rest, " ")
		if !found {
			return id, nil, true
		}
		return id, UnescapeOctal(enc), true
	}
	if rest, found := strings.CutPrefix(line, "%extended-output "); found {
		id, after, found := strings.Cut(rest, " ")
		if !found {
			return "", nil, false
		}
		_, enc, found := strings.Cut(after, ": ")
		if !found {
			_, enc, found = strings.Cut(after, ":")
			if !found {
				return "", nil, false
			}
		}
		return id, UnescapeOctal(enc), true
	}
	return "", nil, false
}
