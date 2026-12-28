package viewer

import (
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// A Viewer is what the viewer block shows: its items, the one shown, the
// view, the scroll position, and inside a folder or archive, the entry
// stepped into. It is safe for concurrent use.
type Viewer struct {
	mu    sync.Mutex
	items []Item
	index int
	docs  map[int]*doc

	view       int  // index into the doc's views
	prevView   int  // view before toggle_hex
	forcedInfo bool // showing info view even when not in d.views
	top        int  // first line shown
	left       int  // first column shown when not wrapped
	wrap       bool // wrap long lines
	numbers    bool // number lines
	header     bool // a table's first row is its header
	details    bool // the details panel is open
	list       bool // the list of items or entries is open

	// In a folder or archive: the entry stepped into, or -1, and the
	// folders stepped into below it.
	sel           int
	pinPath       string // path of a stepped-into entry the filter excludes
	stack         []*doc
	filter        string
	typing        bool // the filter is being typed
	showShortcuts bool // the ? shortcuts overlay is open

	width  int // the content's width at the last Screen, for horizontal paging
	height int // the body's height at the last Screen, for paging
}

// New is a viewer of items, showing the one at index.
func New(items []Item, index int) *Viewer {
	v := &Viewer{numbers: true, header: true, list: true, sel: -1}
	v.open(items, index)
	return v
}

// Open shows items instead, from the one at index.
func (v *Viewer) Open(items []Item, index int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.open(items, index)
}

func (v *Viewer) open(items []Item, index int) {
	v.items, v.index, v.docs = items, index, map[int]*doc{}
	v.reset()
}

// reset goes back to the top of the item shown, in its first view.
func (v *Viewer) reset() {
	v.resetView()
	v.filter = ""
}

// resetView goes back to the top of the item shown, in its first view, and
// keeps the filter.
func (v *Viewer) resetView() {
	v.view, v.prevView, v.forcedInfo, v.top, v.left, v.sel, v.pinPath, v.stack, v.typing, v.showShortcuts = 0, 0, false, 0, 0, -1, "", nil, false, false
}

// cur is the doc of the item shown, read on first use.
func (v *Viewer) cur() *doc {
	if len(v.items) == 0 {
		return &doc{err: fmt.Errorf("no file is open"), views: []string{viewText}}
	}
	if d := v.docs[v.index]; d != nil {
		return d
	}
	d := load(v.items[v.index])
	v.docs[v.index] = d
	return d
}

// base is the folder or archive the viewer is in: the item shown, or the
// folder stepped into below it.
func (v *Viewer) base() *doc {
	if n := len(v.stack); n > 0 {
		return v.stack[n-1]
	}
	return v.cur()
}

// selected is the entry stepped into below b, if any.
func (v *Viewer) selected(b *doc) (entry, bool) {
	es := v.entries(b)
	if v.sel >= 0 && v.sel < len(es) {
		return es[v.sel], true
	}
	if v.pinPath != "" {
		for _, e := range b.entries {
			if e.path == v.pinPath {
				return e, true
			}
		}
	}
	return entry{}, false
}

// stepped reports whether an entry of b is stepped into.
func (v *Viewer) stepped(b *doc) bool {
	_, ok := v.selected(b)
	return ok
}

// shown is the doc whose content fills the view: the entry stepped into,
// or the base.
func (v *Viewer) shown() *doc {
	b := v.base()
	if e, ok := v.selected(b); ok {
		return v.entryDoc(b, e)
	}
	return b
}

func (v *Viewer) entryDoc(b *doc, e entry) *doc {
	if d := b.entryDocs[e.path]; d != nil {
		return d
	}
	var d *doc
	if b.mime == "inode/directory" {
		kind := "file"
		if e.dir {
			kind = "directory"
		}
		d = load(Item{Kind: kind, Path: e.path})
	} else {
		d = b.entryDoc(e)
	}
	if b.entryDocs == nil {
		b.entryDocs = map[string]*doc{}
	}
	b.entryDocs[e.path] = d
	return d
}

// setFilter changes the filter while keeping the currently shown entry
// stepped into or pinned when the filter excludes it.
func (v *Viewer) setFilter(b *doc, filter string) {
	var path string
	if e, ok := v.selected(b); ok {
		path = e.path
	}
	v.filter = filter
	v.sel, v.pinPath = -1, ""
	if path == "" {
		return
	}
	for i, e := range v.entries(b) {
		if e.path == path {
			v.sel = i
			return
		}
	}
	for _, e := range b.entries {
		if e.path == path {
			v.pinPath = path
			return
		}
	}
}

// itemIndices are the indices of the items whose names match the filter.
func (v *Viewer) itemIndices() []int {
	if len(v.items) == 0 {
		return nil
	}
	if v.filter == "" {
		out := make([]int, len(v.items))
		for i := range out {
			out[i] = i
		}
		return out
	}
	lower := strings.ToLower(v.filter)
	var out []int
	for i, it := range v.items {
		if strings.Contains(strings.ToLower(it.Title()), lower) {
			out = append(out, i)
		}
	}
	return out
}

func indexIn(ids []int, x int) int {
	for i, id := range ids {
		if id == x {
			return i
		}
	}
	return -1
}

// nextIn is the first id in ascending ids after x, or -1.
func nextIn(ids []int, x int) int {
	for _, id := range ids {
		if id > x {
			return id
		}
	}
	return -1
}

// prevIn is the last id in ascending ids before x, or -1.
func prevIn(ids []int, x int) int {
	for i := len(ids) - 1; i >= 0; i-- {
		if ids[i] < x {
			return ids[i]
		}
	}
	return -1
}

// entries are b's entries that match the filter.
func (v *Viewer) entries(b *doc) []entry {
	if v.filter == "" {
		return b.entries
	}
	var out []entry
	for _, e := range b.entries {
		if strings.Contains(strings.ToLower(e.name), strings.ToLower(v.filter)) {
			out = append(out, e)
		}
	}
	return out
}

// listing reports whether b lists entries.
func listing(b *doc) bool {
	return b.mime == "inode/directory" || len(b.views) > 0 && b.views[0] == viewArchive
}

// Title is the name of what the viewer shows, for the terminal's title.
func (v *Viewer) Title() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.shown().name
}

// Key handles the key k, named as in a key binding, and reports whether it
// closes the viewer.
func (v *Viewer) Key(k string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.typing {
		b := v.base()
		switch k {
		case "enter", "escape":
			v.typing = false
		case "ctrl+c":
			v.typing = false
			v.setFilter(b, "")
		case "backspace":
			if r := []rune(v.filter); len(r) > 0 {
				v.setFilter(b, string(r[:len(r)-1]))
			}
		case "space":
			v.setFilter(b, v.filter+" ")
		default:
			if utf8.RuneCountInString(k) == 1 {
				v.setFilter(b, v.filter+k)
			}
		}
		return false
	}
	if v.showShortcuts {
		switch k {
		case "?", "escape", "q", "ctrl+c":
			v.showShortcuts = false
		}
		return false
	}
	b := v.base()
	inList := listing(b)
	d := v.shown()
	page := max(v.height-1, 1)
	halfPage := max(v.height/2, 1)
	halfWidth := max(v.width/2, 1)
	switch k {
	case "q", "ctrl+c":
		return true
	case "escape":
		if v.filter != "" {
			v.setFilter(b, "")
			return false
		}
		return true
	case "?":
		v.showShortcuts = true
	case "tab":
		v.forcedInfo = false
		v.view = (v.view + 1) % len(d.views)
		v.top, v.left = 0, 0
	case "shift+tab", "ctrl+shift+tab":
		v.forcedInfo = false
		v.view = (v.view + len(d.views) - 1) % len(d.views)
		v.top, v.left = 0, 0
	case "x":
		if i := indexOf(d.views, viewHex); i >= 0 {
			if !v.forcedInfo && v.view == i {
				v.view = v.prevView
				if v.view < 0 || v.view >= len(d.views) || v.view == i {
					v.view = 0
				}
			} else {
				if !v.forcedInfo {
					v.prevView = v.view
				}
				v.forcedInfo = false
				v.view = i
			}
			v.top, v.left = 0, 0
		}
	case "i":
		v.details = !v.details
	case "w":
		v.wrap = !v.wrap
		v.top = 0
		if v.wrap {
			v.left = 0
		}
	case "#":
		v.numbers = !v.numbers
	case "t":
		v.header = !v.header
	case "n":
		v.list = !v.list
	case "R":
		delete(v.docs, v.index)
		v.stack, v.sel, v.pinPath, v.forcedInfo, v.top, v.left = nil, -1, "", false, 0, 0
	case "/":
		if inList || len(v.items) > 1 {
			v.setFilter(b, "")
			v.typing, v.list = true, true
		}
	case "]", "[", "}", "{":
		v.step(k, inList)
	case "enter":
		if e, ok := v.selected(b); ok {
			if e.dir && inList && b.mime == "inode/directory" {
				v.stack = append(v.stack, v.entryDoc(b, e))
				v.filter = ""
				v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = -1, "", 0, false, 0, 0
			}
		} else if inList {
			if es := v.entries(b); len(es) > 0 {
				v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = 0, "", 0, false, 0, 0
			}
		}
	case "backspace":
		switch {
		case v.sel >= 0 || v.pinPath != "":
			v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = -1, "", 0, false, 0, 0
		case len(v.stack) > 0:
			v.stack = v.stack[:len(v.stack)-1]
			v.filter, v.sel, v.pinPath, v.view, v.forcedInfo, v.top, v.left = "", -1, "", 0, false, 0, 0
		}
	case "down", "j":
		v.top++
	case "up", "k":
		v.top = max(v.top-1, 0)
	case "page_down", "space", "f", "ctrl+f", "ctrl+F":
		v.top += page
	case "page_up", "b", "ctrl+b", "ctrl+B":
		v.top = max(v.top-page, 0)
	case "ctrl+d", "ctrl+D":
		v.top += halfPage
	case "ctrl+u", "ctrl+U":
		v.top = max(v.top-halfPage, 0)
	case "home", "g":
		v.top = 0
	case "end", "G":
		v.top = 1 << 30
	case "left", "h":
		v.left = max(v.left-halfWidth, 0)
	case "right", "l":
		v.left += halfWidth
	}
	return false
}

// step moves to the next, previous, last or first entry of a folder or
// archive, or else item.
func (v *Viewer) step(k string, inList bool) {
	if inList {
		n := len(v.entries(v.base()))
		if n == 0 {
			return
		}
		v.pinPath = ""
		switch k {
		case "]":
			v.sel = min(v.sel+1, n-1)
		case "[":
			v.sel = max(v.sel-1, 0)
		case "}":
			v.sel = n - 1
		case "{":
			v.sel = 0
		}
		v.view, v.forcedInfo, v.top, v.left = 0, false, 0, 0
		return
	}
	if len(v.items) < 2 {
		return
	}
	ids := v.itemIndices()
	if len(ids) == 0 {
		return
	}
	next := v.index
	switch k {
	case "]":
		if i := nextIn(ids, v.index); i >= 0 {
			next = i
		}
	case "[":
		if i := prevIn(ids, v.index); i >= 0 {
			next = i
		}
	case "}":
		next = ids[len(ids)-1]
	case "{":
		next = ids[0]
	}
	if next != v.index {
		v.index = next
		v.resetView()
	}
}

func indexOf(xs []string, x string) int {
	for i, s := range xs {
		if s == x {
			return i
		}
	}
	return -1
}

// Screen is the viewer drawn in w columns and h rows, one string per row,
// each w cells wide.
func (v *Viewer) Screen(w, h int) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	w, h = max(w, 0), max(h, 0)
	if w < 10 || h < 3 {
		return fit([]string{"…"}, w, h)
	}
	bodyH := h - 2
	v.height = bodyH
	b := v.base()
	d := v.shown()
	if v.view >= len(d.views) {
		v.view = 0
	}
	stepped := v.stepped(b)

	// The list column: a folder's or archive's entries, or several items.
	var listLines []string
	listW := 0
	if (listing(b) || len(v.items) > 1) && v.list {
		listW = (w*2 + 4) / 9
		listLines = v.listLines(b, listW, bodyH)
	}
	contentW := w
	if listW > 0 {
		contentW = w - listW - 1
	}
	v.width = contentW

	if v.showShortcuts {
		acts := v.shortcutsLocked()
		var lines []string
		for _, a := range acts {
			ks := strings.Join(a.Keys, ", ")
			lines = append(lines, fmt.Sprintf("  %-18s  %s", ks, a.Title))
		}
		rows := make([]string, 0, h)
		rows = append(rows, headerLine("Keyboard Shortcuts", fmt.Sprintf("%d actions", len(acts)), w))
		for i := range bodyH {
			l := ""
			if i < len(lines) {
				l = lines[i]
			}
			rows = append(rows, pad(cut(l, w), w))
		}
		rows = append(rows, pad("? or esc close shortcuts", w))
		return sanitizeRows(rows)
	}

	var content []string
	var right string
	switch {
	case listing(b) && !stepped && !v.forcedInfo && v.view == 0:
		content = indent(cardLines(b), 1)
		right = v.listRight(b)
	default:
		content, right = v.viewLines(d, contentW, bodyH)
		if listW > 0 {
			content = indent(content, 1)
		}
	}
	if v.details && !(listing(b) && !stepped && !v.forcedInfo && v.view == 0) {
		content = withPanel(content, cardRows(d), contentW, bodyH)
	}

	rows := make([]string, 0, h)
	rows = append(rows, headerLine(v.headerLeft(b, d), right, w))
	for i := range bodyH {
		c := ""
		if i < len(content) {
			c = content[i]
		}
		if listW > 0 {
			l := ""
			if i < len(listLines) {
				l = listLines[i]
			}
			rows = append(rows, pad(l, listW)+"│"+pad(c, contentW))
		} else {
			rows = append(rows, pad(c, w))
		}
	}
	rows = append(rows, pad(v.footer(b, d), w))
	return sanitizeRows(rows)
}

// sanitizeRows removes terminal control characters from every row, keeping
// its cell width because controls take no cells.
func sanitizeRows(rows []string) []string {
	for i, row := range rows {
		rows[i] = sanitize(row)
	}
	return rows
}

func (v *Viewer) headerLeft(b, d *doc) string {
	switch {
	case v.typing:
		return "/" + v.filter
	case listing(b) && v.stepped(b):
		if v.sel >= 0 {
			return fmt.Sprintf("%s · %s · %d of %d", b.name, d.name, v.sel+1, len(v.entries(b)))
		}
		return fmt.Sprintf("%s · %s", b.name, d.name)
	case len(v.items) > 1:
		ids := v.itemIndices()
		if pos := indexIn(ids, v.index); pos >= 0 {
			return fmt.Sprintf("%s · %d of %d", d.name, pos+1, len(ids))
		}
		return d.name
	}
	return d.name
}

func (v *Viewer) listRight(b *doc) string {
	n := len(v.entries(b))
	if b.mime == "inode/directory" {
		return fmt.Sprintf("folder  %d %s", n, plural(n, "item", "items"))
	}
	return fmt.Sprintf("archive  %d %s", n, plural(n, "entry", "entries"))
}

func (v *Viewer) listLines(b *doc, width, height int) []string {
	var names []string
	cur := -1
	if listing(b) {
		for _, e := range v.entries(b) {
			names = append(names, e.name)
		}
		if v.sel >= 0 && v.sel < len(names) {
			cur = v.sel
		}
	} else {
		ids := v.itemIndices()
		for _, i := range ids {
			names = append(names, v.items[i].Title())
		}
		cur = indexIn(ids, v.index)
	}
	first := 0
	if cur >= height {
		first = cur - height + 1
	}
	var out []string
	for i := first; i < len(names) && len(out) < height; i++ {
		mark := "  "
		if i == cur {
			mark = "❯ "
		}
		out = append(out, cut(mark+names[i], width))
	}
	return out
}

// viewLines is the content of d in its current view, and the right end of
// the header.
func (v *Viewer) viewLines(d *doc, w, h int) ([]string, string) {
	if d.err != nil {
		return []string{cut(d.err.Error(), w)}, viewText
	}
	if v.forcedInfo {
		return cardLines(d), viewInfo
	}
	switch d.views[v.view] {
	case viewJSON:
		return v.numbered(d.pretty, w, h, viewJSON)
	case viewTable:
		return v.table(d, w, h)
	case viewHex:
		return v.hex(d, w, h)
	case viewInfo:
		return cardLines(d), viewInfo
	case viewImage:
		return cardLines(d), fmt.Sprintf("image  %d x %d", d.imgW, d.imgH)
	case viewFolder, viewArchive:
		return cardLines(d), v.listRight(d)
	}
	return v.numbered(d.lines, w, h, viewText)
}

// numbered is lines with line numbers, scrolled and cut or wrapped to w.
func (v *Viewer) numbered(lines []string, w, h int, name string) ([]string, string) {
	if len(lines) == 0 {
		return []string{"(empty)"}, name
	}
	numW := max(3, len(fmt.Sprint(len(lines))))
	textW := w
	if v.numbers {
		textW = w - numW - 1
	}
	if v.wrap {
		return v.numberedWrap(lines, max(textW, 1), max(h, 1), numW, name)
	}
	v.top = clamp(v.top, 0, max(len(lines)-h, 0))
	var out []string
	last := v.top
	for i := v.top; i < len(lines) && len(out) < h; i++ {
		text := expandTabs(lines[i])
		parts := []string{skipCells(text, v.left)}
		for j, p := range parts {
			if len(out) >= h {
				break
			}
			prefix := ""
			if v.numbers {
				prefix = strings.Repeat(" ", numW+1)
				if j == 0 {
					prefix = fmt.Sprintf("%*d ", numW, i+1)
				}
			}
			out = append(out, prefix+cut(p, textW))
		}
		last = i
	}
	return out, fmt.Sprintf("%s  %s/%d", name, span(v.top+1, last+1), len(lines))
}

// numberedWrap is numbered in wrap mode, where top counts wrapped rows.
func (v *Viewer) numberedWrap(lines []string, textW, h, numW int, name string) ([]string, string) {
	total := 0
	for _, l := range lines {
		total += wrapCount(expandTabs(l), textW)
	}
	v.top = clamp(v.top, 0, max(total-h, 0))
	var out []string
	row := 0
	firstLine, lastLine := -1, -1
	for i, l := range lines {
		parts := wrapCells(expandTabs(l), textW)
		start := 0
		if row+len(parts) <= v.top {
			row += len(parts)
			continue
		}
		if row < v.top {
			start = v.top - row
		}
		row += len(parts)
		for j := start; j < len(parts) && len(out) < h; j++ {
			prefix := ""
			if v.numbers {
				prefix = strings.Repeat(" ", numW+1)
				if j == start {
					prefix = fmt.Sprintf("%*d ", numW, i+1)
				}
			}
			out = append(out, prefix+cut(parts[j], textW))
			if firstLine < 0 {
				firstLine = i
			}
			lastLine = i
		}
		if len(out) >= h {
			break
		}
	}
	if firstLine < 0 {
		firstLine, lastLine = len(lines)-1, len(lines)-1
	}
	return out, fmt.Sprintf("%s  %s/%d", name, span(firstLine+1, lastLine+1), len(lines))
}

// wrapCount is how many rows wrapCells(s, w) makes.
func wrapCount(s string, w int) int {
	if w <= 0 || cells(s) <= w {
		return 1
	}
	rows, n := 1, 0
	for _, r := range s {
		rw := runeCells(r)
		if n+rw > w {
			rows++
			n = 0
		}
		n += rw
	}
	return rows
}

func span(a, b int) string {
	if a == b {
		return fmt.Sprint(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

// table is a CSV or TSV file's rows in columns, with its first row as the
// header unless t turned it off.
func (v *Viewer) table(d *doc, w, h int) ([]string, string) {
	rows := d.rows
	var head []string
	if v.header && len(rows) > 0 {
		head, rows = rows[0], rows[1:]
	}
	cols := 0
	for _, r := range d.rows {
		cols = max(cols, len(r))
	}
	widths := make([]int, cols)
	for _, r := range d.rows {
		for i, c := range r {
			widths[i] = max(widths[i], cells(c))
		}
	}
	numW := max(3, len(fmt.Sprint(len(rows))))
	line := func(prefix string, r []string) string {
		var b strings.Builder
		b.WriteString(prefix)
		for i, c := range r {
			if i > 0 {
				b.WriteString("  ")
			}
			if i < len(r)-1 {
				b.WriteString(pad(c, widths[i]))
			} else {
				b.WriteString(c)
			}
		}
		return cut(skipCells(b.String(), v.left), w)
	}
	var out []string
	bodyH := h
	if head != nil {
		out = append(out, line(strings.Repeat(" ", numW+1), head))
		bodyH--
	}
	if len(rows) == 0 {
		return out, viewTable
	}
	v.top = clamp(v.top, 0, max(len(rows)-bodyH, 0))
	last := v.top
	for i := v.top; i < len(rows) && len(out) < h; i++ {
		out = append(out, line(fmt.Sprintf("%*d ", numW, i+1), rows[i]))
		last = i
	}
	return out, fmt.Sprintf("%s  %s/%d", viewTable, span(v.top+1, last+1), len(rows))
}

// hex is d's bytes as hexdump -C shows them, 16 to a row when they fit and
// 8 otherwise.
func (v *Viewer) hex(d *doc, w, h int) ([]string, string) {
	per := 16
	if w < 78 {
		per = 8
	}
	n := (len(d.data) + per - 1) / per
	v.top = clamp(v.top, 0, max(n-h, 0))
	var out []string
	end := 0
	for r := v.top; r < n && len(out) < h; r++ {
		off := r * per
		chunk := d.data[off:min(off+per, len(d.data))]
		var b strings.Builder
		fmt.Fprintf(&b, "%08x  ", off)
		for i := range per {
			if i < len(chunk) {
				fmt.Fprintf(&b, "%02x ", chunk[i])
			} else {
				b.WriteString("   ")
			}
			if i == 7 && per == 16 {
				b.WriteByte(' ')
			}
		}
		b.WriteString(" |")
		for _, c := range chunk {
			if c >= 0x20 && c < 0x7f {
				b.WriteByte(c)
			} else {
				b.WriteByte('.')
			}
		}
		b.WriteByte('|')
		out = append(out, b.String())
		end = off + len(chunk)
	}
	size := d.size
	if size == 0 {
		size = int64(len(d.data))
	}
	pct := 100
	if size > 0 {
		pct = int(int64(end) * 100 / size)
	}
	return out, fmt.Sprintf("hex  %d%% of %s", pct, sizeText(size))
}

// cardRows are the facts about d its card lists.
func cardRows(d *doc) [][2]string {
	if d.err != nil {
		return nil
	}
	var rows [][2]string
	rows = append(rows, [2]string{"Type", typeName(d)})
	switch {
	case d.mime == "inode/directory" && d.entries != nil || d.mime == "inode/directory" && d.archive == nil:
		files, dirs, total := 0, 0, int64(0)
		for _, e := range d.entries {
			if e.dir {
				dirs++
			} else {
				files++
				total += e.size
			}
		}
		rows = append(rows, [2]string{"Contents", contents(files, dirs)}, [2]string{"Total size", sizeText(total)})
	case len(d.views) > 0 && d.views[0] == viewArchive:
		files, dirs, total := 0, 0, int64(0)
		for _, e := range d.entries {
			if e.dir {
				dirs++
			} else {
				files++
				total += e.size
			}
		}
		rows = append(rows, [2]string{"Contents", contents(files, dirs)}, [2]string{"Unpacked", sizeText(total)}, [2]string{"Size", sizeText(d.size)})
	default:
		if d.imgW > 0 {
			rows = append(rows, [2]string{"Dimensions", fmt.Sprintf("%d x %d", d.imgW, d.imgH)})
		}
		rows = append(rows, [2]string{"Size", sizeText(d.size)})
	}
	if !d.mtime.IsZero() {
		rows = append(rows, [2]string{"Modified", d.mtime.Local().Format("2006-01-02 15:04")})
	}
	rows = append(rows, [2]string{"Mode", modeText(d.mode)})
	if d.mime != "inode/directory" {
		rows = append(rows, [2]string{"MIME type", d.mime})
	}
	return rows
}

// cardLines is d's card: an empty line, its name, an empty line and its
// facts.
func cardLines(d *doc) []string {
	if d.err != nil {
		return []string{"", "  " + d.err.Error()}
	}
	rows := cardRows(d)
	labelW := 0
	for _, r := range rows {
		labelW = max(labelW, len(r[0]))
	}
	out := []string{"", "  " + d.name, ""}
	for _, r := range rows {
		out = append(out, "  "+pad(r[0], labelW+2)+r[1])
	}
	return out
}

// withPanel puts the details panel to the right of content.
func withPanel(content []string, rows [][2]string, w, h int) []string {
	pw := max(w/3, 20)
	if pw >= w-10 {
		return content
	}
	cw := w - pw - 1
	labelW := 0
	for _, r := range rows {
		labelW = max(labelW, len(r[0]))
	}
	var panel []string
	for _, r := range rows {
		line := " " + pad(r[0], labelW+1) + r[1]
		if cells(line) > pw {
			panel = append(panel, " "+r[0], "   "+r[1])
		} else {
			panel = append(panel, line)
		}
	}
	out := make([]string, h)
	for i := range h {
		c, p := "", ""
		if i < len(content) {
			c = content[i]
		}
		if i < len(panel) {
			p = panel[i]
		}
		out[i] = pad(cut(c, cw), cw) + "│" + cut(p, pw)
	}
	return out
}

func (v *Viewer) footer(b, d *doc) string {
	if v.typing {
		return "type to filter · enter done · escape done"
	}
	var keys []string
	if listing(b) || len(v.items) > 1 {
		keys = append(keys, "] next", "[ previous", "n list")
	}
	stepped := listing(b) && v.stepped(b)
	if stepped {
		keys = append(keys, "backspace out")
	} else if listing(b) || len(v.items) > 1 {
		keys = append(keys, "/ filter")
	}
	views := d.views
	cur := viewInfo
	if !v.forcedInfo && len(views) > 0 {
		cur = views[min(v.view, len(views)-1)]
	}
	if len(views) > 1 {
		next := views[(v.view+1)%len(views)]
		keys = append(keys, "tab "+next)
		if cur != viewHex && next != viewHex && indexOf(views, viewHex) >= 0 {
			keys = append(keys, "x hex")
		}
	}
	keys = append(keys, "i details")
	if !stepped {
		switch cur {
		case viewText, viewJSON:
			if d.err == nil {
				keys = append(keys, "w wrap", "# numbers")
			}
		case viewTable:
			keys = append(keys, "t header")
		}
		if d.archive == nil && !(len(views) > 0 && views[0] == viewArchive) {
			keys = append(keys, "R reload")
		}
	}
	keys = append(keys, "q close")
	return strings.Join(keys, " · ")
}

// typeName is what the card calls d's type.
func typeName(d *doc) string {
	switch d.mime {
	case "inode/directory":
		return "Folder"
	case "text/plain":
		return "Plain text"
	case "text/markdown":
		return "Markdown"
	case "text/csv":
		return "CSV table"
	case "text/tab-separated-values":
		return "TSV table"
	case "application/json":
		return "JSON"
	case "application/x-mach-o":
		return "macOS program"
	case "application/x-executable":
		return "Linux program"
	case "application/zip":
		return "Zip archive"
	case "application/x-tar":
		return "Tar archive"
	case "application/x-compressed-tar":
		return "Tar archive, gzip"
	case "application/gzip":
		return "Gzip file"
	case "application/pdf":
		return "PDF document"
	}
	if t, ok := strings.CutPrefix(d.mime, "image/"); ok {
		return strings.ToUpper(t) + " image"
	}
	if strings.HasPrefix(d.mime, "text/") {
		return "Text"
	}
	return "Binary data"
}

func contents(files, dirs int) string {
	var parts []string
	if files > 0 || dirs == 0 {
		parts = append(parts, fmt.Sprintf("%d %s", files, plural(files, "file", "files")))
	}
	if dirs > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", dirs, plural(dirs, "folder", "folders")))
	}
	return strings.Join(parts, ", ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sizeText is n bytes as the card says it.
func sizeText(n int64) string {
	switch {
	case n == 1:
		return "1 byte"
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1000*1000:
		return fmt.Sprintf("%.1f KB", float64(n)/1000)
	case n < 1000*1000*1000:
		return fmt.Sprintf("%.1f MB", float64(n)/1000/1000)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1000/1000/1000)
}

func modeText(m fs.FileMode) string {
	s := m.String()
	if m.IsDir() && strings.HasPrefix(s, "d") {
		return s
	}
	return s
}

var _ = time.Time{}

func headerLine(left, right string, w int) string {
	left, right = sanitize(left), sanitize(right)
	if w <= 0 {
		return ""
	}
	gap := w - cells(left) - cells(right)
	if gap >= 1 {
		return left + strings.Repeat(" ", gap) + right
	}
	if rc := cells(right); rc >= w {
		return cut(right, w)
	}
	lw := w - cells(right) - 1
	return pad(cut(left, lw), lw) + " " + right
}

func indent(lines []string, n int) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if l != "" {
			l = strings.Repeat(" ", n) + l
		}
		out[i] = l
	}
	return out
}

func fit(lines []string, w, h int) []string {
	w, h = max(w, 0), max(h, 0)
	out := make([]string, h)
	for i := range h {
		if i < len(lines) {
			out[i] = pad(cut(lines[i], w), w)
		} else {
			out[i] = strings.Repeat(" ", w)
		}
	}
	return out
}

func clamp(x, lo, hi int) int { return max(lo, min(x, hi)) }

func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col += runeCells(r)
	}
	return b.String()
}

// wrapCells cuts s into pieces of at most w cells.
func wrapCells(s string, w int) []string {
	s = sanitize(s)
	if w <= 0 || cells(s) <= w {
		return []string{s}
	}
	var out []string
	var b strings.Builder
	n := 0
	for _, r := range s {
		rw := runeCells(r)
		if n+rw > w {
			out = append(out, b.String())
			b.Reset()
			n = 0
		}
		b.WriteRune(r)
		n += rw
	}
	return append(out, b.String())
}
