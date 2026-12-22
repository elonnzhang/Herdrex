package termcodec

import (
	"fmt"
	"html"
	"strconv"
	"strings"
)

// TrimTrailingSpaces, StripANSI and ANSIToHTML shape terminal text the way
// com.superlogical.terminal.format's trim and format options ask for.
func TrimTrailingSpaces(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		cr := strings.HasSuffix(line, "\r")
		if cr {
			line = line[:len(line)-1]
		}
		line = strings.TrimRight(line, " ")
		b.WriteString(line)
		if cr {
			b.WriteByte('\r')
		}
		if i+1 < len(lines) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// escapeLen is the length of the escape sequence at the start of s, or of s
// when it does not end.
func escapeLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			switch c := s[i]; {
			case c >= 0x40 && c <= 0x7e:
				return i + 1
			case c < 0x20 || c > 0x7e:
				return i
			}
		}
		return len(s)
	case ']', 'P', 'X', '^', '_':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	i := 1 // intermediates, then the final byte
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	// Only a byte from 0x30 to 0x7e ends the sequence; anything else, such
	// as the first byte of a UTF-8 character, is text after a bare ESC.
	if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
		return i + 1
	}
	return i
}

func isSGR(seq string) bool {
	if len(seq) < 3 || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	return strings.Trim(seq[2:len(seq)-1], "0123456789;:") == ""
}

// StripANSI removes ANSI/VT escape sequences from s, keeping plain text.
func StripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i += escapeLen(s[i:])
			continue
		}
		j := strings.IndexByte(s[i:], 0x1b)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+j])
		i += j
	}
	return b.String()
}

// ANSIToHTML renders ANSI SGR escape sequences as a <pre> block with inline
// CSS styles, escaping all text safely for HTML.
func ANSIToHTML(s string) string {
	type styleState struct {
		fg, bg                 string
		bold, dim, italic      bool
		underline, strike, inv bool
	}
	var st styleState
	styleCSS := func(x styleState) string {
		fg, bg := x.fg, x.bg
		if x.inv {
			fg, bg = bg, fg
			if fg == "" {
				fg = "#000000"
			}
			if bg == "" {
				bg = "#ffffff"
			}
		}
		var parts []string
		if fg != "" {
			parts = append(parts, "color:"+fg)
		}
		if bg != "" {
			parts = append(parts, "background-color:"+bg)
		}
		if x.bold {
			parts = append(parts, "font-weight:bold")
		}
		if x.dim {
			parts = append(parts, "opacity:0.7")
		}
		if x.italic {
			parts = append(parts, "font-style:italic")
		}
		var deco []string
		if x.underline {
			deco = append(deco, "underline")
		}
		if x.strike {
			deco = append(deco, "line-through")
		}
		if len(deco) > 0 {
			parts = append(parts, "text-decoration:"+strings.Join(deco, " "))
		}
		return strings.Join(parts, ";")
	}

	var b strings.Builder
	b.WriteString("<pre>")
	spanOpen := false
	closeSpan := func() {
		if spanOpen {
			b.WriteString("</span>")
			spanOpen = false
		}
	}
	syncSpan := func() {
		closeSpan()
		if css := styleCSS(st); css != "" {
			b.WriteString(`<span style="`)
			b.WriteString(css)
			b.WriteString(`">`)
			spanOpen = true
		}
	}

	parseInt := func(tok string, emptyVal int) int {
		if tok == "" {
			return emptyVal
		}
		if v, err := strconv.Atoi(tok); err == nil {
			return v
		}
		return -1
	}
	applySGR := func(seq string) {
		body := seq[2 : len(seq)-1]
		if body == "" {
			st = styleState{}
			syncSpan()
			return
		}
		parts := strings.Split(body, ";")
		nums := make([]int, len(parts))
		hasColon := make([]bool, len(parts))
		for i, p := range parts {
			if strings.ContainsRune(p, ':') {
				hasColon[i] = true
				nums[i] = -1
			} else {
				nums[i] = parseInt(p, 0)
			}
		}
		for i := 0; i < len(parts); i++ {
			if hasColon[i] {
				subs := strings.Split(parts[i], ":")
				c := parseInt(subs[0], 0)
				switch c {
				case 4:
					if len(subs) >= 2 && parseInt(subs[1], 0) == 0 {
						st.underline = false
					} else {
						st.underline = true
					}
				case 38, 48:
					isFG := c == 38
					if len(subs) >= 3 && parseInt(subs[1], -1) == 5 {
						col := ansi256Color(parseInt(subs[2], -1))
						if isFG {
							st.fg = col
						} else {
							st.bg = col
						}
					} else if len(subs) >= 5 && parseInt(subs[1], -1) == 2 {
						off := 2
						if len(subs) >= 6 {
							off = 3 // ITU T.416 colorspace id slot (may be empty)
						}
						r := clampByte(parseInt(subs[off], 0))
						g := clampByte(parseInt(subs[off+1], 0))
						bl := clampByte(parseInt(subs[off+2], 0))
						col := fmt.Sprintf("#%02x%02x%02x", r, g, bl)
						if isFG {
							st.fg = col
						} else {
							st.bg = col
						}
					}
				}
				continue
			}
			c := nums[i]
			switch {
			case c == 0:
				st = styleState{}
			case c == 1:
				st.bold = true
			case c == 2:
				st.dim = true
			case c == 3:
				st.italic = true
			case c == 4:
				st.underline = true
			case c == 7:
				st.inv = true
			case c == 9:
				st.strike = true
			case c == 22:
				st.bold, st.dim = false, false
			case c == 23:
				st.italic = false
			case c == 24:
				st.underline = false
			case c == 27:
				st.inv = false
			case c == 29:
				st.strike = false
			case c >= 30 && c <= 37:
				st.fg = ansi16Color(c - 30)
			case c == 39:
				st.fg = ""
			case c >= 40 && c <= 47:
				st.bg = ansi16Color(c - 40)
			case c == 49:
				st.bg = ""
			case c >= 90 && c <= 97:
				st.fg = ansi16Color(c - 90 + 8)
			case c >= 100 && c <= 107:
				st.bg = ansi16Color(c - 100 + 8)
			case (c == 38 || c == 48) && i+1 < len(nums) && !hasColon[i+1]:
				isFG := c == 38
				if nums[i+1] == 5 && i+2 < len(nums) && !hasColon[i+2] {
					col := ansi256Color(nums[i+2])
					if isFG {
						st.fg = col
					} else {
						st.bg = col
					}
					i += 2
				} else if nums[i+1] == 2 && i+4 < len(nums) && !hasColon[i+2] && !hasColon[i+3] && !hasColon[i+4] {
					r, g, bl := clampByte(nums[i+2]), clampByte(nums[i+3]), clampByte(nums[i+4])
					col := fmt.Sprintf("#%02x%02x%02x", r, g, bl)
					if isFG {
						st.fg = col
					} else {
						st.bg = col
					}
					i += 4
				}
			}
		}
		syncSpan()
	}

	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			n := escapeLen(s[i:])
			seq := s[i : i+n]
			if isSGR(seq) {
				applySGR(seq)
			}
			i += n
			continue
		}
		j := strings.IndexByte(s[i:], 0x1b)
		if j < 0 {
			b.WriteString(html.EscapeString(s[i:]))
			break
		}
		b.WriteString(html.EscapeString(s[i : i+j]))
		i += j
	}
	closeSpan()
	b.WriteString("</pre>")
	return b.String()
}

var ansi16 = [16]string{
	"#000000", "#cd0000", "#00cd00", "#cdcd00", "#0000ee", "#cd00cd", "#00cdcd", "#e5e5e5",
	"#7f7f7f", "#ff0000", "#00ff00", "#ffff00", "#5c5cff", "#ff00ff", "#00ffff", "#ffffff",
}

func ansi16Color(i int) string {
	if i < 0 || i >= len(ansi16) {
		return ""
	}
	return ansi16[i]
}

func ansi256Color(n int) string {
	if n < 0 || n > 255 {
		return ""
	}
	if n < 16 {
		return ansi16[n]
	}
	if n < 232 {
		v := n - 16
		r := v / 36
		g := (v / 6) % 6
		b := v % 6
		step := func(x int) int {
			if x == 0 {
				return 0
			}
			return 55 + x*40
		}
		return fmt.Sprintf("#%02x%02x%02x", step(r), step(g), step(b))
	}
	gray := 8 + (n-232)*10
	return fmt.Sprintf("#%02x%02x%02x", gray, gray, gray)
}

func clampByte(v int) int {
	return min(max(v, 0), 255)
}
