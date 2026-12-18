package util

import (
	"fmt"
	"log"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/skip2/go-qrcode"
)

// QRCode renders url as a small QR code, if stderr is a terminal.
func QRCode(url string) (string, bool) {
	info, err := os.Stderr.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return "", false
	}
	code, err := qrcode.New(url, qrcode.Medium)
	if err != nil {
		log.Printf("cannot render QR code: %v", err)
		return "", false
	}
	return code.ToSmallString(false), true
}

// ShowQRCodes prints each URL over its code, as many side by side as the
// terminal is wide. style, if not nil, dresses a URL for the terminal, such
// as in color, without changing how wide it shows.
func ShowQRCodes(urls []string, style func(string) string) {
	var labels, codes []string
	for _, u := range urls {
		if code, ok := QRCode(u); ok {
			labels, codes = append(labels, u), append(codes, code)
		}
	}
	if len(codes) > 0 {
		fmt.Fprintf(os.Stderr, "\n%s", qrGrid(labels, codes, stderrWidth(), style))
	}
}

// qrGapWidth is the space between two codes side by side.
const qrGapWidth = 2

// qrGrid lays out the codes with each label over its code, in rows as wide as
// width allows; one to a row when width is 0, unknown.
func qrGrid(labels, codes []string, width int, style func(string) string) string {
	if style == nil {
		style = func(s string) string { return s }
	}
	cols := make([][]string, len(codes))
	colWidth := 0
	for i, c := range codes {
		cols[i] = strings.Split(strings.TrimRight(c, "\n"), "\n")
		colWidth = max(colWidth, utf8.RuneCountInString(labels[i]), utf8.RuneCountInString(cols[i][0]))
	}
	perRow := max(1, (width+qrGapWidth)/(colWidth+qrGapWidth))
	gap := strings.Repeat(" ", qrGapWidth)
	var b strings.Builder
	for start := 0; start < len(codes); start += perRow {
		row := cols[start:min(start+perRow, len(codes))]
		height := 0
		for _, c := range row {
			height = max(height, len(c))
		}
		for line := -1; line < height; line++ {
			var cells []string
			for j, c := range row {
				cell := ""
				switch {
				case line < 0:
					cell = labels[start+j]
				case line < len(c):
					cell = c[line]
				}
				pad := strings.Repeat(" ", colWidth-utf8.RuneCountInString(cell))
				if line < 0 {
					cell = style(cell)
				}
				cells = append(cells, cell+pad)
			}
			b.WriteString(strings.TrimRight(strings.Join(cells, gap), " "))
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return b.String()
}
