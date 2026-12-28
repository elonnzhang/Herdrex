package viewer

import (
	"strings"
	"unicode"
)

// isControl reports whether r is a terminal control character that must
// never reach the terminal: C0, DEL or a C1 control.
func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f
}

// sanitize is s without terminal control characters.
func sanitize(s string) string {
	if strings.IndexFunc(s, isControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s)
}

// runeCells is how many terminal cells r takes: 0 for a combining or
// control rune, 2 for a wide one, and 1 otherwise.
func runeCells(r rune) int {
	switch {
	case isControl(r):
		return 0
	case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200b:
		return 0
	case r >= 0x1100 && (r <= 0x115f || r == 0x2329 || r == 0x232a ||
		r >= 0x2e80 && r <= 0xa4cf && r != 0x303f ||
		r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff ||
		r >= 0xfe30 && r <= 0xfe4f ||
		r >= 0xff00 && r <= 0xff60 ||
		r >= 0xffe0 && r <= 0xffe6 ||
		r >= 0x1f300 && r <= 0x1f64f ||
		r >= 0x1f900 && r <= 0x1f9ff ||
		r >= 0x20000 && r <= 0x3fffd):
		return 2
	}
	return 1
}

// cells is how many terminal cells s takes.
func cells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

// cut is s cut to at most w cells, without control characters.
func cut(s string, w int) string {
	s = sanitize(s)
	if cells(s) <= w {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		rw := runeCells(r)
		if n+rw > w {
			break
		}
		b.WriteRune(r)
		n += rw
	}
	return b.String()
}

// pad is s cut or padded with spaces to exactly w cells.
func pad(s string, w int) string {
	s = cut(s, w)
	if n := cells(s); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}

// skipCells drops the first skip terminal cells of s.
func skipCells(s string, skip int) string {
	s = sanitize(s)
	if skip <= 0 {
		return s
	}
	n := 0
	for i, r := range s {
		if n >= skip {
			return s[i:]
		}
		n += runeCells(r)
	}
	return ""
}
