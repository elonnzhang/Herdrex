package bridge

import (
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

const (
	defaultBlobReadBytes = 49152  // 48 KiB
	maxBlobReadBytes     = 983040 // 960 KiB
)

type blobEntry struct {
	id      int
	block   string
	data    string
	expires time.Time
}

// blobStore holds large terminal outputs, selections, and clipboard copies for
// paginated reads via blob_read and clipboard_read.
type blobStore struct {
	ttl      time.Duration
	maxBytes int

	mu      sync.Mutex
	nextID  int
	total   int
	entries []blobEntry // oldest first
}

func newBlobStore(ttl time.Duration, maxBytes int) *blobStore {
	return &blobStore{ttl: ttl, maxBytes: maxBytes}
}

func (s *blobStore) sweepLocked(now time.Time) {
	keep := s.entries[:0]
	for _, e := range s.entries {
		if now.Before(e.expires) {
			keep = append(keep, e)
		} else {
			s.total -= len(e.data)
		}
	}
	clear(s.entries[len(keep):])
	s.entries = keep
}

func (s *blobStore) appendLocked(e blobEntry) bool {
	e.data = strings.ToValidUTF8(e.data, "\uFFFD")
	now := time.Now()
	s.sweepLocked(now)
	if len(e.data) > s.maxBytes {
		return false
	}
	for len(s.entries) > 0 && s.total+len(e.data) > s.maxBytes {
		s.total -= len(s.entries[0].data)
		s.entries[0] = blobEntry{}
		s.entries = s.entries[1:]
	}
	e.expires = now.Add(s.ttl)
	s.entries = append(s.entries, e)
	s.total += len(e.data)
	return true
}

func (s *blobStore) put(block, data string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID + 1
	if !s.appendLocked(blobEntry{id: id, block: block, data: data}) {
		return 0, false
	}
	s.nextID = id
	return id, true
}

func (s *blobStore) putWithID(id int, block, data string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id > s.nextID {
		s.nextID = id
	}
	return s.appendLocked(blobEntry{id: id, block: block, data: data})
}

func (s *blobStore) deleteBlock(block string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.entries[:0]
	for _, e := range s.entries {
		if e.block != block {
			keep = append(keep, e)
		} else {
			s.total -= len(e.data)
		}
	}
	clear(s.entries[len(keep):])
	s.entries = keep
}

func (s *blobStore) read(block string, id, offset, maxBytes int) (resolvedID int, chunk string, total int, eof bool, err error) {
	if id < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "id must not be negative", 400)
	}
	if offset < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "offset must not be negative", 400)
	}
	if maxBytes < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "max_bytes must not be negative", 400)
	}
	if maxBytes == 0 {
		maxBytes = defaultBlobReadBytes
	} else if maxBytes > maxBlobReadBytes {
		maxBytes = maxBlobReadBytes
	}

	s.mu.Lock()
	s.sweepLocked(time.Now())
	var found *blobEntry
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := &s.entries[i]
		if e.block != block {
			continue
		}
		if id == 0 || e.id == id {
			cp := *e
			found = &cp
			break
		}
	}
	s.mu.Unlock()

	if found == nil {
		return 0, "", 0, false, rex.NewError(rex.CodeNotFound, "stored result not found", 404)
	}
	total = len(found.data)
	if offset >= total {
		return found.id, "", total, true, nil
	}
	if !utf8.RuneStart(found.data[offset]) {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "offset falls inside a UTF-8 character", 400)
	}
	chunk = cutJSONString(found.data[offset:], maxBytes)
	eof = offset+len(chunk) >= total
	return found.id, chunk, total, eof, nil
}

// jsonCharBytes is the number of bytes encoding r takes inside a JSON string
// (without surrounding quotes).
func jsonCharBytes(r rune, size int) int {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&':
		return 6 // Go's default json.Marshal escapes HTML characters as \u00XX
	}
	if r < 0x20 || r == '\u2028' || r == '\u2029' {
		return 6
	}
	return size
}

// cutJSONString returns the longest UTF-8 prefix of s whose JSON-encoded
// string body (without surrounding quotes) is at most maxBytes bytes.
// When maxBytes > 0 and even the first rune exceeds maxBytes once JSON-escaped,
// it still emits the first rune so paginated readers always advance.
func cutJSONString(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	used := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		n := jsonCharBytes(r, size)
		if used+n > maxBytes {
			if i == 0 {
				return s[:size]
			}
			return s[:i]
		}
		used += n
		i += size
	}
	return s
}

func intArg(args P, key string) (int, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	f, ok := raw.(float64)
	if !ok || f != float64(int(f)) {
		return 0, true, rex.NewError(rex.CodeBadRequest, key+" must be an integer", 400)
	}
	return int(f), true, nil
}

func trimTrailingSpaces(s string) string {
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

// ansiToHTML renders ANSI SGR escape sequences as a <pre> block with inline
// CSS styles, escaping all text safely for HTML.
func ansiToHTML(s string) string {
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
