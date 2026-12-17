package hcbridge

import (
	"bytes"
	"context"
	"encoding/base64"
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
	maxClipboardText     = 64 << 10
	maxOSC52Payload      = 6 << 20 // covers > 4 MiB decoded base64 without unbounded growth
	maxOSC52SelLen       = 64
)

type bridgeBlobStores struct {
	blobs      *blobStore
	clipboards *blobStore
}

var (
	blobStoresMu  sync.Mutex
	blobStoresMap = map[string]*bridgeBlobStores{}
)

func (b *Bridge) blobStores() *bridgeBlobStores {
	blobStoresMu.Lock()
	defer blobStoresMu.Unlock()
	s := blobStoresMap[b.instance]
	if s == nil {
		s = &bridgeBlobStores{
			blobs:      newBlobStore(5*time.Minute, 16<<20),
			clipboards: newBlobStore(2*time.Minute, 4<<20),
		}
		blobStoresMap[b.instance] = s
	}
	return s
}

func (b *Bridge) closeBlobStores() {
	blobStoresMu.Lock()
	delete(blobStoresMap, b.instance)
	blobStoresMu.Unlock()
}

func (b *Bridge) forgetBlockBlobs(blockID string) {
	blobStoresMu.Lock()
	s := blobStoresMap[b.instance]
	blobStoresMu.Unlock()
	if s == nil {
		return
	}
	s.blobs.deleteBlock(blockID)
	s.clipboards.deleteBlock(blockID)
}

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
	return min(i+1, len(s))
}

func isSGR(seq string) bool {
	if len(seq) < 3 || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	return strings.Trim(seq[2:len(seq)-1], "0123456789;:") == ""
}

// stripANSI removes ANSI/VT escape sequences from s, keeping plain text.
func stripANSI(s string) string {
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

func (b *Bridge) termFormat(ctx context.Context, blockID, addr string, args P) (any, error) {
	reqFmt := args.str("format")
	switch reqFmt {
	case "", "text", "vt", "html":
	default:
		return nil, rex.NewError(rex.CodeBadRequest, "unsupported format "+reqFmt, 400)
	}
	maxBytes, hasMaxBytes, err := intArg(args, "max_bytes")
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, rex.NewError(rex.CodeBadRequest, "max_bytes must not be negative", 400)
	}
	if maxBytes > maxBlobReadBytes {
		maxBytes = maxBlobReadBytes
	}

	lines := 1000
	if sb, ok := args["scrollback"].(bool); ok && !sb {
		lines = 0
	}
	if area := args.str("area"); area == "screen" || area == "visible" {
		lines = 0
	}

	text, err := b.HC.Read(ctx, addr, lines)
	if err != nil {
		return nil, hcError(err)
	}
	content := strings.ToValidUTF8(text, "\uFFFD")
	if reqFmt == "" || reqFmt == "text" {
		content = stripANSI(content)
	}
	if trim, _ := args["trim"].(bool); trim {
		content = trimTrailingSpaces(content)
	}
	if reqFmt == "html" {
		content = ansiToHTML(content)
	}

	if hasMaxBytes && maxBytes > 0 {
		chunk := cutJSONString(content, maxBytes)
		eof := len(chunk) >= len(content)
		out := map[string]any{
			"content": chunk,
			"eof":     eof,
		}
		if len(content) > 0 {
			out["total"] = len(content)
		}
		if !eof {
			id, ok := b.blobStores().blobs.put(blockID, content)
			if !ok {
				return nil, rex.NewError(rex.CodeTooLarge, "formatted output exceeds blob store limit", 413)
			}
			out["id"] = id
		}
		return out, nil
	}
	return map[string]any{"content": content}, nil
}

func (b *Bridge) termBlobRead(blockID string, clipboard bool, args P) (any, error) {
	id, _, err := intArg(args, "id")
	if err != nil {
		return nil, err
	}
	offset, _, err := intArg(args, "offset")
	if err != nil {
		return nil, err
	}
	maxBytes, _, err := intArg(args, "max_bytes")
	if err != nil {
		return nil, err
	}
	stores := b.blobStores()
	store := stores.blobs
	if clipboard {
		store = stores.clipboards
	}
	resolvedID, data, total, eof, err := store.read(blockID, id, offset, maxBytes)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id":    resolvedID,
		"data":  data,
		"total": total,
		"eof":   eof,
	}, nil
}

type osc52State uint8

const (
	oscIdle osc52State = iota
	oscEsc
	oscBracket
	osc5
	osc52
	oscSel
	oscPayload
	oscPayloadEsc
	oscOverflow
	oscOverflowEsc
)

// osc52Parser extracts OSC 52 clipboard payloads (\x1b]52;<sel>;<b64>(\x07|\x1b\\))
// from a streaming byte feed across arbitrary chunk boundaries.
type osc52Parser struct {
	state  osc52State
	selLen int
	buf    []byte
}

func (p *osc52Parser) reset() {
	p.state = oscIdle
	p.selLen = 0
	p.resetBuf()
}

func (p *osc52Parser) resetBuf() {
	if cap(p.buf) > 64<<10 {
		p.buf = nil
	} else {
		p.buf = p.buf[:0]
	}
}

func (p *osc52Parser) feed(data []byte) []string {
	var out []string
	for i := 0; i < len(data); i++ {
		if p.state == oscIdle {
			idx := bytes.IndexByte(data[i:], 0x1b)
			if idx < 0 {
				break
			}
			i += idx
			p.state = oscEsc
			continue
		}
		c := data[i]
		switch p.state {
		case oscEsc:
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscBracket:
			switch c {
			case '5':
				p.state = osc5
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case osc5:
			switch c {
			case '2':
				p.state = osc52
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case osc52:
			switch c {
			case ';':
				p.state = oscSel
				p.selLen = 0
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscSel:
			switch {
			case c == ';':
				p.state = oscPayload
				p.resetBuf()
			case c == 0x1b:
				p.state = oscEsc
			case c == 0x07 || c == 0x18 || c == 0x1a || p.selLen >= maxOSC52SelLen:
				p.state = oscIdle
			default:
				p.selLen++
			}
		case oscPayload:
			switch c {
			case 0x07:
				out = append(out, string(p.buf))
				p.resetBuf()
				p.state = oscIdle
			case 0x1b:
				p.state = oscPayloadEsc
			case 0x18, 0x1a:
				p.resetBuf()
				p.state = oscIdle
			default:
				if len(p.buf) < maxOSC52Payload {
					p.buf = append(p.buf, c)
				} else {
					p.resetBuf()
					p.state = oscOverflow
				}
			}
		case oscPayloadEsc:
			if c == '\\' {
				out = append(out, string(p.buf))
				p.resetBuf()
				p.state = oscIdle
				continue
			}
			p.resetBuf()
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscOverflow:
			switch c {
			case 0x07, 0x18, 0x1a:
				p.state = oscIdle
			case 0x1b:
				p.state = oscOverflowEsc
			}
		case oscOverflowEsc:
			if c == '\\' {
				p.state = oscIdle
				continue
			}
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		}
	}
	return out
}

func decodeOSC52Base64(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, nil
	}
	if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
		return raw, nil
	}
	if !strings.ContainsRune(b64, '=') {
		return base64.RawStdEncoding.DecodeString(b64)
	}
	return nil, base64.CorruptInputError(0)
}

// emitClipboard stores a decoded OSC 52 clipboard copy and emits a
// clipboard_written block event matching Rex 1.0.1 (omitting "bytes" and
// "text" when empty, and omitting "text" when larger than maxClipboardText).
func (b *Bridge) emitClipboard(addr, blockID, b64 string) {
	if b64 == "?" {
		return
	}
	sid := b.sessionIDForAddr(addr)
	if sid == "" {
		return
	}
	raw, err := decodeOSC52Base64(b64)
	if err != nil {
		return
	}
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	id, stored := b.blobStores().clipboards.put(blockID, text)
	p := map[string]any{}
	if stored {
		p["id"] = id
	}
	if len(text) > 0 {
		p["bytes"] = len(text)
		if len(text) <= maxClipboardText {
			p["text"] = text
		}
	}
	emitBlockEvent(b.srv.SessionEvent, sid, blockID, "clipboard_written", p)
}
